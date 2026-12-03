package emulator

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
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

// OpenFGAEngine runs an isolated in-process OpenFGA v1 server backed by
// memory.MemoryBackend (matching OpenFGA 1.14.x semantics without external DBs).
type OpenFGAEngine struct {
	mu       sync.RWMutex
	ds       storage.OpenFGADatastore
	svr      *fgaserver.Server
	mux      http.Handler
	apiToken string
	events   *EventLog
}

// NewOpenFGAEngine constructs an in-process OpenFGA server protected by a
// per-instance bearer token (generated automatically if apiToken is empty).
func NewOpenFGAEngine(apiToken string, events *EventLog) (*OpenFGAEngine, error) {
	if apiToken == "" {
		b := make([]byte, 12)
		if _, err := rand.Read(b); err != nil {
			return nil, fmt.Errorf("generating OpenFGA token: %w", err)
		}
		apiToken = "emu-fga-" + hex.EncodeToString(b)
	}
	eng := &OpenFGAEngine{
		apiToken: apiToken,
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

// Reset replaces the in-memory datastore cleanly and closes any prior server.
func (e *OpenFGAEngine) Reset() error {
	ds := memory.New(memory.WithMaxTuplesPerWrite(openfgaMaxTuplesPerWrite))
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
	oldSvr := e.svr
	oldDS := e.ds
	e.ds = ds
	e.svr = svr
	e.mux = mux
	e.mu.Unlock()

	if oldSvr != nil {
		oldSvr.Close()
	}
	if oldDS != nil {
		oldDS.Close()
	}
	return nil
}

// Close shuts down the OpenFGA server and underlying memory datastore.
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
