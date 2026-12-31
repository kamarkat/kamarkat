package previewaccess

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

// ErrNoObject is a StaticObjects answer for a key the bucket does not hold.
var ErrNoObject = errors.New("no such object")

// StaticObject is one object of a static export.
type StaticObject struct {
	Body        io.ReadCloser
	ContentType string
	Size        int64
	ETag        string
}

// StaticObjects reads published exports from object storage (ADR-108 amendment 2026-12-25, published apps).
type StaticObjects interface {
	Open(ctx context.Context, bucket, key string) (StaticObject, error)
}

// serveStatic answers a request on a published host from its export: the path's object, a directory's index.html,
// and the export's index.html for an app route (a path with no extension), as a single-page app expects.
func (s *Server) serveStatic(w http.ResponseWriter, r *http.Request, rec *computev1alpha1.PreviewAccess) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "a published app answers GET and HEAD", http.StatusMethodNotAllowed)
		return
	}
	if s.Static == nil {
		s.Log.Info("static export without object storage", "namespace", rec.Namespace, "preview", rec.Name)
		w.Header().Set("X-Preview-Access", StateUnavailable)
		http.Error(w, "this preview service reads no object storage", http.StatusServiceUnavailable)
		return
	}
	ref := rec.Spec.StaticRef
	clean := path.Clean("/" + r.URL.Path)
	rel := strings.TrimPrefix(clean, "/")
	if rel == "" || strings.HasSuffix(r.URL.Path, "/") {
		rel = path.Join(rel, "index.html")
	}
	obj, err := s.Static.Open(r.Context(), ref.Bucket, ref.Prefix+rel)
	if errors.Is(err, ErrNoObject) && path.Ext(rel) == "" {
		// An app route: the export's document answers it, and is typed as the document it is (ADR-127 §3).
		rel = "index.html"
		obj, err = s.Static.Open(r.Context(), ref.Bucket, ref.Prefix+rel)
	}
	if errors.Is(err, ErrNoObject) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.Log.Info("static export read failed", "namespace", rec.Namespace, "preview", rec.Name, "error", err.Error())
		w.Header().Set("X-Preview-Access", StateUnavailable)
		http.Error(w, "the published app could not be read", http.StatusServiceUnavailable)
		return
	}
	defer obj.Body.Close()
	contentType := obj.ContentType
	if contentType == "" || contentType == "application/octet-stream" || contentType == "binary/octet-stream" {
		if byExt := mime.TypeByExtension(path.Ext(rel)); byExt != "" {
			contentType = byExt
		}
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("X-Content-Type-Options", "nosniff")
	// Revalidated on every load: a republish changes the export behind the same host.
	h.Set("Cache-Control", "no-cache")
	if obj.ETag != "" {
		etag := `"` + strings.Trim(obj.ETag, `"`) + `"`
		h.Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if obj.Size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.Copy(w, obj.Body)
	}
}
