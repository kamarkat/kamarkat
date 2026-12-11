package emulator

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	fgalogger "github.com/openfga/openfga/pkg/logger"
	httpmiddleware "github.com/openfga/openfga/pkg/middleware/http"
	fgaserver "github.com/openfga/openfga/pkg/server"
	serverErrors "github.com/openfga/openfga/pkg/server/errors"
	"github.com/openfga/openfga/pkg/storage"
	"github.com/openfga/openfga/pkg/storage/memory"
	"github.com/openfga/openfga/pkg/storage/migrate"
	fgapostgres "github.com/openfga/openfga/pkg/storage/postgres"
	"github.com/openfga/openfga/pkg/storage/sqlcommon"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

const openfgaMaxTuplesPerWrite = 100

// OpenFGASnapshot captures stores, models, and tuples for /__emu/snapshot & /restore.
type OpenFGASnapshot struct {
	Stores []openfgaStoreSnapshot
}

type openfgaStoreSnapshot struct {
	Store  *openfgav1.Store
	Models []*openfgav1.AuthorizationModel
	Tuples []*openfgav1.TupleKey
}

func (s openfgaStoreSnapshot) MarshalJSON() ([]byte, error) {
	type rawStore struct {
		Store  json.RawMessage   `json:"store,omitempty"`
		Models []json.RawMessage `json:"models,omitempty"`
		Tuples []json.RawMessage `json:"tuples,omitempty"`
	}
	var out rawStore
	if s.Store != nil {
		b, err := protojson.Marshal(s.Store)
		if err != nil {
			return nil, err
		}
		out.Store = b
	}
	for _, m := range s.Models {
		b, err := protojson.Marshal(m)
		if err != nil {
			return nil, err
		}
		out.Models = append(out.Models, b)
	}
	for _, t := range s.Tuples {
		b, err := protojson.Marshal(t)
		if err != nil {
			return nil, err
		}
		out.Tuples = append(out.Tuples, b)
	}
	return json.Marshal(out)
}

func (s *openfgaStoreSnapshot) UnmarshalJSON(data []byte) error {
	type rawStore struct {
		Store  json.RawMessage   `json:"store,omitempty"`
		Models []json.RawMessage `json:"models,omitempty"`
		Tuples []json.RawMessage `json:"tuples,omitempty"`
	}
	var raw rawStore
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw.Store) > 0 {
		st := &openfgav1.Store{}
		if err := protojson.Unmarshal(raw.Store, st); err != nil {
			return err
		}
		s.Store = st
	}
	s.Models = make([]*openfgav1.AuthorizationModel, 0, len(raw.Models))
	for _, mb := range raw.Models {
		m := &openfgav1.AuthorizationModel{}
		if err := protojson.Unmarshal(mb, m); err != nil {
			return err
		}
		s.Models = append(s.Models, m)
	}
	s.Tuples = make([]*openfgav1.TupleKey, 0, len(raw.Tuples))
	for _, tb := range raw.Tuples {
		tk := &openfgav1.TupleKey{}
		if err := protojson.Unmarshal(tb, tk); err != nil {
			return err
		}
		s.Tuples = append(s.Tuples, tk)
	}
	return nil
}

// OpenFGAEngine runs an isolated in-process OpenFGA v1 server backed by
// memory.MemoryBackend (matching OpenFGA 1.14.x semantics without external DBs).
type OpenFGAEngine struct {
	mu       sync.RWMutex
	ds       storage.OpenFGADatastore
	svr      *fgaserver.Server
	mux      http.Handler
	grpcSrv  *grpc.Server
	apiToken string
	pgURI    string
	events   *EventLog
}

// NewOpenFGAEngine constructs an in-process OpenFGA server protected by a
// per-instance bearer token (generated automatically if apiToken is empty).
func NewOpenFGAEngine(apiToken string, events *EventLog) (*OpenFGAEngine, error) {
	return newOpenFGAEngine(apiToken, "", events)
}

// NewPostgresOpenFGAEngine constructs an in-process OpenFGA server backed by
// its own PostgreSQL database (used for Lakekeeper's isolated OpenFGA store).
func NewPostgresOpenFGAEngine(pgURI, apiToken string, events *EventLog) (*OpenFGAEngine, error) {
	if strings.TrimSpace(pgURI) == "" {
		return nil, fmt.Errorf("postgres URI is required for NewPostgresOpenFGAEngine")
	}
	return newOpenFGAEngine(apiToken, pgURI, events)
}

func newOpenFGAEngine(apiToken, pgURI string, events *EventLog) (*OpenFGAEngine, error) {
	if apiToken == "" {
		b := make([]byte, 12)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("generating OpenFGA token: %w", err)
		}
		apiToken = "emu-fga-" + hex.EncodeToString(b)
	}
	eng := &OpenFGAEngine{
		apiToken: apiToken,
		pgURI:    pgURI,
		events:   events,
	}
	if err := eng.Reset(); err != nil {
		return nil, err
	}
	return eng, nil
}

// Token returns the preshared bearer token required on API calls.
func (e *OpenFGAEngine) Token() string {
	return e.apiToken
}

// Reset replaces the datastore cleanly (in-memory or Postgres-backed) and closes any prior server.
func (e *OpenFGAEngine) Reset() error {
	e.mu.Lock()
	oldSvr := e.svr
	oldDS := e.ds
	e.svr = nil
	e.ds = nil
	e.mu.Unlock()
	if oldSvr != nil {
		oldSvr.Close()
	}
	if oldDS != nil {
		oldDS.Close()
	}

	var ds storage.OpenFGADatastore
	if e.pgURI != "" {
		if err := migrate.RunMigrations(migrate.MigrationConfig{
			Engine: "postgres",
			URI:    e.pgURI,
		}); err != nil {
			return fmt.Errorf("migrating OpenFGA postgres database: %w", err)
		}
		cfg := sqlcommon.NewConfig()
		cfg.MaxTuplesPerWriteField = openfgaMaxTuplesPerWrite
		var err error
		ds, err = fgapostgres.New(e.pgURI, cfg)
		if err != nil {
			return fmt.Errorf("opening OpenFGA postgres datastore: %w", err)
		}
	} else {
		ds = memory.New(memory.WithMaxTuplesPerWrite(openfgaMaxTuplesPerWrite))
	}

	svr, err := fgaserver.NewServerWithOpts(
		fgaserver.WithDatastore(ds),
		fgaserver.WithLogger(fgalogger.NewNoopLogger()),
	)
	if err != nil {
		ds.Close()
		return fmt.Errorf("initializing OpenFGA server: %w", err)
	}

	mux := runtime.NewServeMux(
		runtime.WithMarshalerOption(runtime.MIMEWildcard, &runtime.JSONPb{
			MarshalOptions: protojson.MarshalOptions{
				UseProtoNames:     true,
				EmitDefaultValues: true,
			},
			UnmarshalOptions: protojson.UnmarshalOptions{
				DiscardUnknown: true,
			},
		}),
		runtime.WithForwardResponseOption(httpmiddleware.HTTPResponseModifier),
		runtime.WithErrorHandler(func(c context.Context, _ *runtime.ServeMux, _ runtime.Marshaler, w http.ResponseWriter, r *http.Request, err error) {
			intCode := serverErrors.ConvertToEncodedErrorCode(status.Convert(err))
			httpmiddleware.CustomHTTPErrorHandler(c, w, r, serverErrors.NewEncodedError(intCode, err.Error()))
		}),
		runtime.WithOutgoingHeaderMatcher(func(s string) (string, bool) { return s, true }),
	)
	if err := openfgav1.RegisterOpenFGAServiceHandlerServer(context.Background(), mux, svr); err != nil {
		svr.Close()
		ds.Close()
		return fmt.Errorf("registering OpenFGA HTTP handlers: %w", err)
	}

	e.mu.Lock()
	e.ds = ds
	e.svr = svr
	e.mux = mux
	e.mu.Unlock()
	return nil
}

// StartGRPC starts a gRPC listener for OpenFGA (consumed by Lakekeeper's authz-openfga client)
// protected by e.apiToken and returns its http://127.0.0.1:<port> URL.
func (e *OpenFGAEngine) StartGRPC() (string, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	authUnary := func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if info != nil && strings.HasPrefix(info.FullMethod, "/grpc.health.v1.Health/") {
			return handler(ctx, req)
		}
		if e.apiToken != "" {
			md, _ := metadata.FromIncomingContext(ctx)
			authVals := md.Get("authorization")
			ok := false
			for _, v := range authVals {
				const pfx = "Bearer "
				if strings.HasPrefix(v, pfx) && subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(v, pfx)), []byte(e.apiToken)) == 1 {
					ok = true
					break
				}
			}
			if !ok {
				return nil, status.Error(codes.Unauthenticated, "missing or invalid OpenFGA bearer token")
			}
		}
		e.mu.RLock()
		curSvr := e.svr
		e.mu.RUnlock()
		if curSvr == nil {
			return nil, status.Error(codes.Unavailable, "openfga server restarting")
		}
		return handler(ctx, req)
	}
	gs := grpc.NewServer(grpc.UnaryInterceptor(authUnary))
	// Register proxy OpenFGAServiceServer delegating dynamically to e.svr so Reset() works seamlessly.
	openfgav1.RegisterOpenFGAServiceServer(gs, &dynamicOpenFGAServer{eng: e})
	hs := health.NewServer()
	hs.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(gs, hs)

	e.mu.Lock()
	if e.grpcSrv != nil {
		e.grpcSrv.Stop()
	}
	e.grpcSrv = gs
	e.mu.Unlock()

	go func() { _ = gs.Serve(ln) }()
	return "http://" + ln.Addr().String(), nil
}

type dynamicOpenFGAServer struct {
	openfgav1.UnimplementedOpenFGAServiceServer
	eng *OpenFGAEngine
}

func (d *dynamicOpenFGAServer) current() (*fgaserver.Server, error) {
	d.eng.mu.RLock()
	s := d.eng.svr
	d.eng.mu.RUnlock()
	if s == nil {
		return nil, status.Error(codes.Unavailable, "openfga not initialized")
	}
	return s, nil
}

func (d *dynamicOpenFGAServer) Read(ctx context.Context, r *openfgav1.ReadRequest) (*openfgav1.ReadResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.Read(ctx, r)
}
func (d *dynamicOpenFGAServer) Write(ctx context.Context, r *openfgav1.WriteRequest) (*openfgav1.WriteResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.Write(ctx, r)
}
func (d *dynamicOpenFGAServer) Check(ctx context.Context, r *openfgav1.CheckRequest) (*openfgav1.CheckResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.Check(ctx, r)
}
func (d *dynamicOpenFGAServer) BatchCheck(ctx context.Context, r *openfgav1.BatchCheckRequest) (*openfgav1.BatchCheckResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.BatchCheck(ctx, r)
}
func (d *dynamicOpenFGAServer) Expand(ctx context.Context, r *openfgav1.ExpandRequest) (*openfgav1.ExpandResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.Expand(ctx, r)
}
func (d *dynamicOpenFGAServer) ListObjects(ctx context.Context, r *openfgav1.ListObjectsRequest) (*openfgav1.ListObjectsResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.ListObjects(ctx, r)
}
func (d *dynamicOpenFGAServer) ListUsers(ctx context.Context, r *openfgav1.ListUsersRequest) (*openfgav1.ListUsersResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.ListUsers(ctx, r)
}
func (d *dynamicOpenFGAServer) ReadAuthorizationModels(ctx context.Context, r *openfgav1.ReadAuthorizationModelsRequest) (*openfgav1.ReadAuthorizationModelsResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.ReadAuthorizationModels(ctx, r)
}
func (d *dynamicOpenFGAServer) ReadAuthorizationModel(ctx context.Context, r *openfgav1.ReadAuthorizationModelRequest) (*openfgav1.ReadAuthorizationModelResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.ReadAuthorizationModel(ctx, r)
}
func (d *dynamicOpenFGAServer) WriteAuthorizationModel(ctx context.Context, r *openfgav1.WriteAuthorizationModelRequest) (*openfgav1.WriteAuthorizationModelResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.WriteAuthorizationModel(ctx, r)
}
func (d *dynamicOpenFGAServer) CreateStore(ctx context.Context, r *openfgav1.CreateStoreRequest) (*openfgav1.CreateStoreResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.CreateStore(ctx, r)
}
func (d *dynamicOpenFGAServer) DeleteStore(ctx context.Context, r *openfgav1.DeleteStoreRequest) (*openfgav1.DeleteStoreResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.DeleteStore(ctx, r)
}
func (d *dynamicOpenFGAServer) GetStore(ctx context.Context, r *openfgav1.GetStoreRequest) (*openfgav1.GetStoreResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.GetStore(ctx, r)
}
func (d *dynamicOpenFGAServer) ListStores(ctx context.Context, r *openfgav1.ListStoresRequest) (*openfgav1.ListStoresResponse, error) {
	s, err := d.current()
	if err != nil {
		return nil, err
	}
	return s.ListStores(ctx, r)
}

// CloseGRPC stops the optional OpenFGA gRPC server cleanly on shutdown.
func (e *OpenFGAEngine) CloseGRPC() {
	e.mu.Lock()
	gs := e.grpcSrv
	e.grpcSrv = nil
	e.mu.Unlock()
	if gs != nil {
		gs.GracefulStop()
	}
}

// Close shuts down the OpenFGA server and underlying datastore.
func (e *OpenFGAEngine) Close() {
	e.mu.Lock()
	svr := e.svr
	ds := e.ds
	e.svr = nil
	e.ds = nil
	e.mux = nil
	e.mu.Unlock()
	if svr != nil {
		svr.Close()
	}
	if ds != nil {
		ds.Close()
	}
}

// Handler returns the HTTP handler serving /healthz and OpenFGA REST API routes.
func (e *OpenFGAEngine) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			writeJSONResp(w, http.StatusOK, map[string]string{"status": "SERVING"})
			return
		}
		if e.apiToken != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(e.apiToken)) != 1 {
				if e.events != nil {
					e.events.Record(EventRecord{
						Kind:    "auth",
						Target:  r.URL.Path,
						Policy:  "openfga-preshared-key",
						Message: "missing or invalid OpenFGA bearer token",
					})
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"invalid bearer token"}`))
				return
			}
		}

		e.mu.RLock()
		h := e.mux
		e.mu.RUnlock()
		if h == nil {
			http.Error(w, "openfga shutting down", http.StatusServiceUnavailable)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Snapshot exports every store, authorization model, and tuple currently in memory.
func (e *OpenFGAEngine) Snapshot(ctx context.Context) (OpenFGASnapshot, error) {
	e.mu.RLock()
	ds := e.ds
	e.mu.RUnlock()
	if ds == nil {
		return OpenFGASnapshot{}, nil
	}

	var out OpenFGASnapshot
	var token string
	for {
		stores, next, err := ds.ListStores(ctx, storage.ListStoresOptions{
			Pagination: storage.NewPaginationOptions(50, token),
		})
		if err != nil {
			return OpenFGASnapshot{}, err
		}
		for _, st := range stores {
			item := openfgaStoreSnapshot{Store: st}
			var mTok string
			for {
				models, nextM, err := ds.ReadAuthorizationModels(ctx, st.GetId(), storage.ReadAuthorizationModelsOptions{
					Pagination: storage.NewPaginationOptions(50, mTok),
				})
				if err != nil {
					return OpenFGASnapshot{}, err
				}
				item.Models = append(item.Models, models...)
				if nextM == "" {
					break
				}
				mTok = nextM
			}
			// ReadAuthorizationModels returns newest-first; reverse so restore writes oldest-first.
			for i, j := 0, len(item.Models)-1; i < j; i, j = i+1, j-1 {
				item.Models[i], item.Models[j] = item.Models[j], item.Models[i]
			}
			it, err := ds.Read(ctx, st.GetId(), storage.ReadFilter{}, storage.ReadOptions{})
			if err != nil {
				return OpenFGASnapshot{}, err
			}
			for {
				t, err := it.Next(ctx)
				if err != nil {
					if err == storage.ErrIteratorDone {
						break
					}
					it.Stop()
					return OpenFGASnapshot{}, err
				}
				if t.GetKey() != nil {
					item.Tuples = append(item.Tuples, t.GetKey())
				}
			}
			it.Stop()
			out.Stores = append(out.Stores, item)
		}
		if next == "" {
			break
		}
		token = next
	}
	return out, nil
}

// Restore resets the in-memory datastore and restores all stores, models, and tuples
// preserving original store IDs and authorization model IDs.
func (e *OpenFGAEngine) Restore(ctx context.Context, snap OpenFGASnapshot) error {
	if err := e.Reset(); err != nil {
		return err
	}
	e.mu.RLock()
	ds := e.ds
	e.mu.RUnlock()
	if ds == nil {
		return nil
	}
	for _, st := range snap.Stores {
		if _, err := ds.CreateStore(ctx, st.Store); err != nil {
			return err
		}
		for _, m := range st.Models {
			if err := ds.WriteAuthorizationModel(ctx, st.Store.GetId(), m); err != nil {
				return err
			}
		}
		for i := 0; i < len(st.Tuples); i += openfgaMaxTuplesPerWrite {
			end := i + openfgaMaxTuplesPerWrite
			if end > len(st.Tuples) {
				end = len(st.Tuples)
			}
			if err := ds.Write(ctx, st.Store.GetId(), nil, st.Tuples[i:end]); err != nil {
				return err
			}
		}
	}
	return nil
}
