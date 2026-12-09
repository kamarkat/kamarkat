package analytics

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// TokenReviewer authenticates a projected ServiceAccount token for an audience
// and returns its username (system:serviceaccount:<ns>:<sa>).
type TokenReviewer interface {
	Review(ctx context.Context, token, audience string) (string, error)
}

// ErrUnauthenticated is a token that is not valid for the audience.
var ErrUnauthenticated = errors.New("unauthenticated")

// Signer signs a SHA-256 digest with an application's signing key, returning
// an ASN.1 DER ECDSA signature.
type Signer interface {
	Sign(ctx context.Context, sum []byte) ([]byte, error)
	KeyID() string
}

// LocalSigner signs with a key in memory: `kakt emu`'s per-instance key.
type LocalSigner struct {
	Key *ecdsa.PrivateKey
	ID  string
}

func (l LocalSigner) Sign(_ context.Context, sum []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, l.Key, sum)
}

func (l LocalSigner) KeyID() string { return l.ID }

// BuilderApp is the application a declared builder publishes for.
type BuilderApp struct {
	App    string
	Signer Signer
}

// Service is the builder-facing half of the capability (ADR-123 §4, §4a): the
// platform registry, under /v2/, and POST /v1/sign. Both authenticate the
// caller's projected token (audience analytics-signing), and admit only a
// declared builder workload; everything a builder reads or writes is its own
// application's. `kakt emu` and analytics-controller run the same Service.
type Service struct {
	Reviewer TokenReviewer
	// Builders resolves an authenticated builder id (kubernetes://<ns>/<sa>)
	// to its application; false when it is no declared builder.
	Builders func(builderID string) (BuilderApp, bool)
	Store    ArtefactStore
	// Host is the registry as builders name it (ANALYTICS_REGISTRY).
	Host string

	mu      sync.Mutex
	uploads map[string]upload
}

type upload struct {
	app  string
	data []byte
}

// Registry path patterns (OCI distribution-spec v1.1, the subset builders use).
var (
	ociUploadRE   = regexp.MustCompile(`^/v2/(.+)/blobs/uploads/([0-9a-f]{32})?$`)
	ociBlobRE     = regexp.MustCompile(`^/v2/(.+)/blobs/(sha256:[0-9a-f]{64})$`)
	ociManifestRE = regexp.MustCompile(`^/v2/(.+)/manifests/([A-Za-z0-9_][A-Za-z0-9._-]{0,127}|sha256:[0-9a-f]{64})$`)
	ociRepoRE     = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
)

// RegistryAPIPrefix is the OCI distribution API's root.
const RegistryAPIPrefix = "/v2/"

// Handler serves /v2/ and SignPath.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(http.MethodPost+" "+SignPath, s.handleSign)
	mux.HandleFunc(RegistryAPIPrefix, s.handleRegistry)
	return mux
}

func serviceError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set(HeaderContentType, MediaTypeJSON)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// builder authenticates the request's bearer token and resolves its application.
func (s *Service) builder(r *http.Request) (string, BuilderApp, int, string) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get(HeaderAuthorization), BearerPrefix))
	if token == "" {
		return "", BuilderApp{}, http.StatusUnauthorized, "a projected ServiceAccount token is required"
	}
	user, err := s.Reviewer.Review(r.Context(), token, SigningAudience)
	if errors.Is(err, ErrUnauthenticated) {
		return "", BuilderApp{}, http.StatusUnauthorized, "the token is not valid for audience " + SigningAudience
	}
	if err != nil {
		return "", BuilderApp{}, http.StatusBadGateway, "token review failed"
	}
	builderID := ""
	if rest, ok := strings.CutPrefix(user, ServiceAccountUserPrefix); ok {
		builderID = BuilderWorkloadIDScheme + strings.Replace(rest, ":", "/", 1)
	}
	app, ok := s.Builders(builderID)
	if !ok {
		return "", BuilderApp{}, http.StatusForbidden, user + " is not a declared builder"
	}
	return builderID, app, 0, ""
}

// handleSign signs build provenance for a declared builder workload only. The
// builder identity in the provenance is the authenticated ServiceAccount,
// never a value the caller supplies.
func (s *Service) handleSign(w http.ResponseWriter, r *http.Request) {
	builderID, app, code, msg := s.builder(r)
	if code != 0 {
		serviceError(w, code, "analytics signing: "+msg)
		return
	}
	var req SignBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		serviceError(w, http.StatusBadRequest, "analytics signing: "+err.Error())
		return
	}
	if req.Source.GitCommit == "" || req.Repository == "" {
		serviceError(w, http.StatusBadRequest, "analytics signing: repository, digest, source.uri and source.gitCommit are required")
		return
	}
	host, segs, err := CanonicalRepository(req.Source.URI)
	if err != nil {
		serviceError(w, http.StatusBadRequest, "analytics signing: "+err.Error())
		return
	}
	uri := "https://" + host + "/" + strings.Join(segs, "/")
	h, err := digestHex(req.Digest)
	if err != nil {
		serviceError(w, http.StatusBadRequest, "analytics signing: "+err.Error())
		return
	}
	if err := hasStoredManifest(r.Context(), s.Store, app.App, req.Repository, req.Digest); err != nil {
		serviceError(w, http.StatusNotFound, "analytics signing: the artefact is not in the registry: "+err.Error())
		return
	}
	st := Statement{Type: InTotoStatementType, PredicateType: SLSAProvenanceType,
		Subject: []Subject{{Name: s.Host + "/" + req.Repository, Digest: map[string]string{"sha256": h}}}}
	st.Predicate.BuildDefinition.BuildType = BuildTypeBuilderWorkload
	st.Predicate.BuildDefinition.ExternalParameters.Source.URI = uri
	st.Predicate.BuildDefinition.ExternalParameters.Source.Digest = map[string]string{"gitCommit": req.Source.GitCommit}
	st.Predicate.RunDetails.Builder.ID = builderID
	env, err := SignStatementWith(r.Context(), st, app.Signer)
	if err != nil {
		serviceError(w, http.StatusBadGateway, "analytics signing: "+err.Error())
		return
	}
	if err := s.storeAttestation(r.Context(), app.App, req.Repository, req.Digest, env); err != nil {
		serviceError(w, http.StatusInternalServerError, "analytics signing: publishing the attestation: "+err.Error())
		return
	}
	tag, _ := AttestationTag(req.Digest)
	w.Header().Set(HeaderContentType, MediaTypeJSON)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"artefact":    s.Host + "/" + req.Repository + "@" + req.Digest,
		"attestation": s.Host + "/" + req.Repository + ":" + tag,
		"builder":     builderID,
	})
}

func (s *Service) storeAttestation(ctx context.Context, app, repo, digest string, env Envelope) error {
	tag, err := AttestationTag(digest)
	if err != nil {
		return err
	}
	body, err := json.Marshal(env)
	if err != nil {
		return err
	}
	cfg, layer := DigestOf(emptyConfig), DigestOf(body)
	if err := s.Store.PutBlob(ctx, app, cfg, emptyConfig); err != nil {
		return err
	}
	if err := s.Store.PutBlob(ctx, app, layer, body); err != nil {
		return err
	}
	m := ociManifest{SchemaVersion: 2, MediaType: OCIManifestMediaType, ArtifactType: AttestationMediaType,
		Config: ociDescriptor{MediaType: ociEmptyMediaType, Digest: cfg, Size: int64(len(emptyConfig))},
		Layers: []ociDescriptor{{MediaType: AttestationMediaType, Digest: layer, Size: int64(len(body))}}}
	mb, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.Store.PutManifest(ctx, app, repo, tag, mb)
}

func newUploadID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// handleRegistry serves the subset of the OCI distribution API a builder
// needs: monolithic and chunked blob uploads, blob reads and existence checks,
// and manifests by tag or digest. Nothing is listed or deleted through it.
func (s *Service) handleRegistry(w http.ResponseWriter, r *http.Request) {
	_, app, code, msg := s.builder(r)
	if code != 0 {
		serviceError(w, code, "analytics registry: "+msg)
		return
	}
	ctx := r.Context()
	path := r.URL.Path
	if path == RegistryAPIPrefix {
		w.WriteHeader(http.StatusOK)
		return
	}
	repoOK := func(repo string) bool {
		if !ociRepoRE.MatchString(repo) {
			serviceError(w, http.StatusBadRequest, fmt.Sprintf("analytics registry: %q is not a repository name", repo))
			return false
		}
		return true
	}
	if m := ociUploadRE.FindStringSubmatch(path); m != nil {
		if !repoOK(m[1]) {
			return
		}
		s.handleUpload(w, r, app.App, m[1], m[2])
		return
	}
	if m := ociBlobRE.FindStringSubmatch(path); m != nil {
		if !repoOK(m[1]) {
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			serviceError(w, http.StatusMethodNotAllowed, "analytics registry: blobs are read with GET or HEAD")
			return
		}
		b, err := s.Store.Blob(ctx, app.App, m[2])
		if errors.Is(err, ErrArtefactNotFound) {
			serviceError(w, http.StatusNotFound, "analytics registry: blob unknown")
			return
		}
		if err != nil {
			serviceError(w, http.StatusInternalServerError, "analytics registry: "+err.Error())
			return
		}
		w.Header().Set("Docker-Content-Digest", m[2])
		w.Header().Set("Content-Length", fmt.Sprint(len(b)))
		w.Header().Set(HeaderContentType, ociBlobMediaType)
		if r.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
		return
	}
	if m := ociManifestRE.FindStringSubmatch(path); m != nil {
		if !repoOK(m[1]) {
			return
		}
		repo, ref := m[1], m[2]
		switch r.Method {
		case http.MethodPut:
			b, err := io.ReadAll(io.LimitReader(r.Body, maxManifestBytes+1))
			if err != nil || len(b) > maxManifestBytes {
				serviceError(w, http.StatusBadRequest, "analytics registry: manifest unreadable or too large")
				return
			}
			d := DigestOf(b)
			if strings.HasPrefix(ref, "sha256:") && ref != d {
				serviceError(w, http.StatusBadRequest, "analytics registry: manifest does not hash to "+ref)
				return
			}
			var mf ociManifest
			if err := json.Unmarshal(b, &mf); err != nil || mf.MediaType != OCIManifestMediaType {
				serviceError(w, http.StatusBadRequest, "analytics registry: only OCI image manifests are accepted")
				return
			}
			for _, desc := range append([]ociDescriptor{mf.Config}, mf.Layers...) {
				if _, err := s.Store.Blob(ctx, app.App, desc.Digest); err != nil {
					serviceError(w, http.StatusBadRequest, "analytics registry: manifest names unknown blob "+desc.Digest)
					return
				}
			}
			if err := s.Store.PutManifest(ctx, app.App, repo, ref, b); err != nil {
				serviceError(w, http.StatusInternalServerError, "analytics registry: "+err.Error())
				return
			}
			w.Header().Set("Docker-Content-Digest", d)
			w.Header().Set("Location", ociManifestPath(repo, d))
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet, http.MethodHead:
			b, err := s.Store.Manifest(ctx, app.App, repo, ref)
			if errors.Is(err, ErrArtefactNotFound) {
				serviceError(w, http.StatusNotFound, "analytics registry: manifest unknown")
				return
			}
			if err != nil {
				serviceError(w, http.StatusInternalServerError, "analytics registry: "+err.Error())
				return
			}
			w.Header().Set("Docker-Content-Digest", DigestOf(b))
			w.Header().Set("Content-Length", fmt.Sprint(len(b)))
			w.Header().Set(HeaderContentType, OCIManifestMediaType)
			if r.Method == http.MethodGet {
				_, _ = w.Write(b)
			}
		default:
			serviceError(w, http.StatusMethodNotAllowed, "analytics registry: manifests are read with GET or HEAD and written with PUT")
		}
		return
	}
	serviceError(w, http.StatusNotFound, "analytics registry: unsupported path")
}

func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request, app, repo, id string) {
	ctx := r.Context()
	finish := func(data []byte, digest string) bool {
		if DigestOf(data) != digest {
			serviceError(w, http.StatusBadRequest, "analytics registry: upload does not hash to "+digest)
			return false
		}
		if err := s.Store.PutBlob(ctx, app, digest, data); err != nil {
			serviceError(w, http.StatusInternalServerError, "analytics registry: "+err.Error())
			return false
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Location", ociBlobPath(repo, digest))
		w.WriteHeader(http.StatusCreated)
		return true
	}
	readBody := func() ([]byte, bool) {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxLayerBytes+1))
		if err != nil || len(b) > maxLayerBytes {
			serviceError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("analytics registry: a blob is at most %d bytes", maxLayerBytes))
			return nil, false
		}
		return b, true
	}
	s.mu.Lock()
	if s.uploads == nil {
		s.uploads = map[string]upload{}
	}
	s.mu.Unlock()
	switch {
	case r.Method == http.MethodPost && id == "":
		if d := r.URL.Query().Get("digest"); d != "" {
			if b, ok := readBody(); ok {
				finish(b, d)
			}
			return
		}
		nid, err := newUploadID()
		if err != nil {
			serviceError(w, http.StatusInternalServerError, err.Error())
			return
		}
		s.mu.Lock()
		s.uploads[nid] = upload{app: app}
		s.mu.Unlock()
		w.Header().Set("Location", ociBlobUploadsPath(repo)+nid)
		w.Header().Set("Range", "0-0")
		w.WriteHeader(http.StatusAccepted)
	case (r.Method == http.MethodPatch || r.Method == http.MethodPut) && id != "":
		s.mu.Lock()
		u, ok := s.uploads[id]
		s.mu.Unlock()
		if !ok || u.app != app {
			serviceError(w, http.StatusNotFound, "analytics registry: upload unknown")
			return
		}
		b, ok := readBody()
		if !ok {
			return
		}
		u.data = append(u.data, b...)
		if len(u.data) > maxLayerBytes {
			serviceError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("analytics registry: a blob is at most %d bytes", maxLayerBytes))
			return
		}
		if r.Method == http.MethodPatch {
			s.mu.Lock()
			s.uploads[id] = u
			s.mu.Unlock()
			w.Header().Set("Location", ociBlobUploadsPath(repo)+id)
			w.Header().Set("Range", fmt.Sprintf("0-%d", max(len(u.data)-1, 0)))
			w.WriteHeader(http.StatusAccepted)
			return
		}
		s.mu.Lock()
		delete(s.uploads, id)
		s.mu.Unlock()
		finish(u.data, r.URL.Query().Get("digest"))
	default:
		serviceError(w, http.StatusMethodNotAllowed, "analytics registry: unsupported upload request")
	}
}

// SignStatementWith signs a statement into a DSSE envelope with signer.
func SignStatementWith(ctx context.Context, st Statement, signer Signer) (Envelope, error) {
	payload, err := json.Marshal(st)
	if err != nil {
		return Envelope{}, err
	}
	sum := sha256.Sum256(pae(DSSEPayloadType, payload))
	sig, err := signer.Sign(ctx, sum[:])
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{
		PayloadType: DSSEPayloadType,
		Payload:     encodeB64(payload),
		Signatures:  []Signature{{KeyID: signer.KeyID(), Sig: encodeB64(sig)}},
	}, nil
}
