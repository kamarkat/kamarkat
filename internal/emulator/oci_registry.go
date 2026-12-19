package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var (
	ociRegRepoRE     = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	ociRegDigestRE   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	ociRegTagRE      = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
	ociRegUploadIDRE = regexp.MustCompile(`^[0-9a-f]{16,64}$`)
)

// OCIRegistry serves a persistent local OCI Distribution v1.1 registry under /v2/
// so developers and CI shims can `oras push` pack/artifact manifests and `ateapi`
// can materialize pinned `@sha256:` image volumes into host Actor directories.
type OCIRegistry struct {
	rootDir string
	host    string
	url     string

	mu      sync.Mutex
	uploads map[string][]byte
}

// NewOCIRegistry creates or reloads a persistent OCI registry backed by stateDir/oci.
func NewOCIRegistry(stateDir string) (*OCIRegistry, error) {
	rootDir := filepath.Join(stateDir, "oci")
	for _, sub := range []string{"blobs/sha256", "manifests"} {
		if err := os.MkdirAll(filepath.Join(rootDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("initializing oci registry storage: %w", err)
		}
	}
	return &OCIRegistry{
		rootDir: rootDir,
		uploads: map[string][]byte{},
	}, nil
}

// SetEndpoint records the bound scheme://host:port and host:port after HTTP server start.
func (r *OCIRegistry) SetEndpoint(endpointURL string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.url = strings.TrimRight(endpointURL, "/")
	r.host = hostPortFromURL(endpointURL)
}

// URL returns the base URL of the OCI registry (e.g. https://127.0.0.1:PORT).
func (r *OCIRegistry) URL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.url
}

// Host returns host:port for image references (e.g. 127.0.0.1:PORT).
func (r *OCIRegistry) Host() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.host
}

// Handler returns the HTTP handler implementing the OCI Distribution v1.1 API subset.
func (r *OCIRegistry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		if p == "/v2" || p == "/v2/" {
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{}"))
			return
		}
		if !strings.HasPrefix(p, "/v2/") {
			http.NotFound(w, req)
			return
		}
		rest := strings.TrimPrefix(p, "/v2/")

		if repo, ok := strings.CutSuffix(rest, "/tags/list"); ok && ociRegRepoRE.MatchString(repo) {
			if req.Method != http.MethodGet {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			r.handleTagsList(w, repo)
			return
		}

		if idx := strings.LastIndex(rest, "/blobs/uploads/"); idx > 0 {
			repo := rest[:idx]
			id := rest[idx+len("/blobs/uploads/"):]
			if !ociRegRepoRE.MatchString(repo) {
				ociError(w, http.StatusBadRequest, "NAME_INVALID", "invalid repository name")
				return
			}
			if id == "" && req.Method == http.MethodPost {
				r.handleStartUpload(w, req, repo)
				return
			}
			if ociRegUploadIDRE.MatchString(id) {
				r.handleUploadChunk(w, req, repo, id)
				return
			}
			http.NotFound(w, req)
			return
		}

		if idx := strings.LastIndex(rest, "/blobs/"); idx > 0 {
			repo := rest[:idx]
			digest := rest[idx+len("/blobs/"):]
			if !ociRegRepoRE.MatchString(repo) || !ociRegDigestRE.MatchString(digest) {
				ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "invalid blob digest or repository")
				return
			}
			r.handleBlob(w, req, digest)
			return
		}

		if idx := strings.LastIndex(rest, "/manifests/"); idx > 0 {
			repo := rest[:idx]
			ref := rest[idx+len("/manifests/"):]
			if !ociRegRepoRE.MatchString(repo) || (!ociRegDigestRE.MatchString(ref) && !ociRegTagRE.MatchString(ref)) {
				ociError(w, http.StatusBadRequest, "MANIFEST_INVALID", "invalid manifest reference or repository")
				return
			}
			r.handleManifest(w, req, repo, ref)
			return
		}

		http.NotFound(w, req)
	})
}

func (r *OCIRegistry) handleStartUpload(w http.ResponseWriter, req *http.Request, repo string) {
	if digest := strings.TrimSpace(req.URL.Query().Get("digest")); digest != "" {
		if !ociRegDigestRE.MatchString(digest) {
			ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "invalid digest")
			return
		}
		data, err := io.ReadAll(io.LimitReader(req.Body, 128<<20))
		if err != nil {
			ociError(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", err.Error())
			return
		}
		if sha256Digest(data) != digest {
			ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "uploaded bytes do not match digest")
			return
		}
		if err := r.putBlob(digest, data); err != nil {
			ociError(w, http.StatusInternalServerError, "BLOB_UPLOAD_UNKNOWN", err.Error())
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Location", "/v2/"+repo+"/blobs/"+digest)
		w.WriteHeader(http.StatusCreated)
		return
	}

	var raw [16]byte
	_, _ = rand.Read(raw[:])
	id := hex.EncodeToString(raw[:])
	var initBuf []byte
	if req.ContentLength > 0 {
		var err error
		initBuf, err = io.ReadAll(io.LimitReader(req.Body, 128<<20))
		if err != nil {
			ociError(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", err.Error())
			return
		}
	}
	r.mu.Lock()
	r.uploads[id] = initBuf
	r.mu.Unlock()

	w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
	w.Header().Set("Docker-Upload-UUID", id)
	w.Header().Set("Range", fmt.Sprintf("0-%d", max(0, len(initBuf)-1)))
	w.WriteHeader(http.StatusAccepted)
}

func (r *OCIRegistry) handleUploadChunk(w http.ResponseWriter, req *http.Request, repo, id string) {
	switch req.Method {
	case http.MethodPatch:
		chunk, err := io.ReadAll(io.LimitReader(req.Body, 128<<20))
		if err != nil {
			ociError(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", err.Error())
			return
		}
		r.mu.Lock()
		cur, ok := r.uploads[id]
		if !ok {
			r.mu.Unlock()
			ociError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "upload not found")
			return
		}
		r.uploads[id] = append(cur, chunk...)
		total := len(r.uploads[id])
		r.mu.Unlock()

		w.Header().Set("Location", "/v2/"+repo+"/blobs/uploads/"+id)
		w.Header().Set("Docker-Upload-UUID", id)
		w.Header().Set("Range", fmt.Sprintf("0-%d", max(0, total-1)))
		w.WriteHeader(http.StatusAccepted)
	case http.MethodPut:
		digest := strings.TrimSpace(req.URL.Query().Get("digest"))
		if !ociRegDigestRE.MatchString(digest) {
			ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "digest query parameter is required")
			return
		}
		tail, err := io.ReadAll(io.LimitReader(req.Body, 128<<20))
		if err != nil {
			ociError(w, http.StatusBadRequest, "BLOB_UPLOAD_INVALID", err.Error())
			return
		}
		r.mu.Lock()
		cur, ok := r.uploads[id]
		if ok {
			delete(r.uploads, id)
		}
		r.mu.Unlock()
		if !ok {
			ociError(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "upload not found")
			return
		}
		full := append(cur, tail...)
		if sha256Digest(full) != digest {
			ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "uploaded bytes do not match digest")
			return
		}
		if err := r.putBlob(digest, full); err != nil {
			ociError(w, http.StatusInternalServerError, "BLOB_UPLOAD_UNKNOWN", err.Error())
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Location", "/v2/"+repo+"/blobs/"+digest)
		w.WriteHeader(http.StatusCreated)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (r *OCIRegistry) handleBlob(w http.ResponseWriter, req *http.Request, digest string) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	data, err := r.GetBlob(digest)
	if err != nil {
		ociError(w, http.StatusNotFound, "BLOB_UNKNOWN", "blob not found")
		return
	}
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (r *OCIRegistry) handleManifest(w http.ResponseWriter, req *http.Request, repo, ref string) {
	switch req.Method {
	case http.MethodPut:
		raw, err := io.ReadAll(io.LimitReader(req.Body, 16<<20))
		if err != nil {
			ociError(w, http.StatusBadRequest, "MANIFEST_INVALID", err.Error())
			return
		}
		if !json.Valid(raw) {
			ociError(w, http.StatusBadRequest, "MANIFEST_INVALID", "manifest must be valid JSON")
			return
		}
		digest := sha256Digest(raw)
		if strings.HasPrefix(ref, "sha256:") && ref != digest {
			ociError(w, http.StatusBadRequest, "DIGEST_INVALID", "manifest digest mismatch")
			return
		}
		if err := r.putManifest(repo, ref, digest, req.Header.Get("Content-Type"), raw); err != nil {
			ociError(w, http.StatusInternalServerError, "MANIFEST_INVALID", err.Error())
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Location", "/v2/"+repo+"/manifests/"+digest)
		w.WriteHeader(http.StatusCreated)
	case http.MethodGet, http.MethodHead:
		raw, mediaType, digest, err := r.GetManifest(repo, ref)
		if err != nil {
			ociError(w, http.StatusNotFound, "MANIFEST_UNKNOWN", "manifest not found")
			return
		}
		if mediaType == "" {
			mediaType = "application/vnd.oci.image.manifest.v1+json"
		}
		w.Header().Set("Docker-Content-Digest", digest)
		w.Header().Set("Content-Type", mediaType)
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write(raw)
		}
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (r *OCIRegistry) handleTagsList(w http.ResponseWriter, repo string) {
	dir := filepath.Join(r.rootDir, "manifests", filepath.FromSlash(repo))
	entries, err := os.ReadDir(dir)
	var tags []string
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, "sha256:") || strings.HasSuffix(name, ".ctype") {
				continue
			}
			tags = append(tags, name)
		}
	}
	sort.Strings(tags)
	writeJSONResp(w, http.StatusOK, map[string]any{"name": repo, "tags": tags})
}

func (r *OCIRegistry) putBlob(digest string, data []byte) error {
	hexPart := strings.TrimPrefix(digest, "sha256:")
	p := filepath.Join(r.rootDir, "blobs", "sha256", hexPart)
	return os.WriteFile(p, data, 0o644)
}

// GetBlob reads a stored OCI blob by sha256:<hex> digest.
func (r *OCIRegistry) GetBlob(digest string) ([]byte, error) {
	if !ociRegDigestRE.MatchString(digest) {
		return nil, fmt.Errorf("invalid blob digest %q", digest)
	}
	hexPart := strings.TrimPrefix(digest, "sha256:")
	return os.ReadFile(filepath.Join(r.rootDir, "blobs", "sha256", hexPart))
}

func (r *OCIRegistry) putManifest(repo, ref, digest, contentType string, raw []byte) error {
	dir := filepath.Join(r.rootDir, "manifests", filepath.FromSlash(repo))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, k := range []string{ref, digest} {
		if err := os.WriteFile(filepath.Join(dir, k), raw, 0o644); err != nil {
			return err
		}
		if contentType != "" {
			_ = os.WriteFile(filepath.Join(dir, k+".ctype"), []byte(contentType), 0o644)
		}
	}
	return nil
}

// GetManifest returns the stored manifest bytes, content-type, and sha256 digest.
func (r *OCIRegistry) GetManifest(repo, ref string) ([]byte, string, string, error) {
	dir := filepath.Join(r.rootDir, "manifests", filepath.FromSlash(repo))
	raw, err := os.ReadFile(filepath.Join(dir, ref))
	if err != nil {
		return nil, "", "", err
	}
	ctypeBytes, _ := os.ReadFile(filepath.Join(dir, ref+".ctype"))
	ctype := strings.TrimSpace(string(ctypeBytes))
	if ctype == "" {
		var probe struct {
			MediaType string `json:"mediaType"`
		}
		if json.Unmarshal(raw, &probe) == nil && probe.MediaType != "" {
			ctype = probe.MediaType
		}
	}
	return raw, ctype, sha256Digest(raw), nil
}

// UnpackImageRef extracts all tar/tar+gzip layers of a pushed OCI image reference
// (e.g. 127.0.0.1:PORT/repo@sha256:...) into destDir for host-process volume mounts.
func (r *OCIRegistry) UnpackImageRef(imageRef, destDir string) error {
	repo, ref, err := parseLocalOCIRef(imageRef, r.Host())
	if err != nil {
		return err
	}
	raw, _, _, err := r.GetManifest(repo, ref)
	if err != nil {
		return fmt.Errorf("loading OCI manifest %s@%s: %w", repo, ref, err)
	}
	var manifest struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
		Layers []struct {
			Digest    string `json:"digest"`
			MediaType string `json:"mediaType"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return fmt.Errorf("decoding OCI manifest %s: %w", imageRef, err)
	}
	if len(manifest.Manifests) > 0 && len(manifest.Layers) == 0 {
		subRaw, _, _, err := r.GetManifest(repo, manifest.Manifests[0].Digest)
		if err != nil {
			return fmt.Errorf("loading index child manifest %s: %w", manifest.Manifests[0].Digest, err)
		}
		if err := json.Unmarshal(subRaw, &manifest); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	for _, layer := range manifest.Layers {
		blob, err := r.GetBlob(layer.Digest)
		if err != nil {
			return fmt.Errorf("loading OCI layer %s for %s: %w", layer.Digest, imageRef, err)
		}
		if err := extractOCILayer(blob, layer.MediaType, destDir); err != nil {
			return fmt.Errorf("extracting OCI layer %s for %s: %w", layer.Digest, imageRef, err)
		}
	}
	return nil
}

func parseLocalOCIRef(imageRef, expectedHost string) (repo, ref string, err error) {
	slash := strings.IndexByte(imageRef, '/')
	if slash <= 0 {
		return "", "", fmt.Errorf("OCI reference %q has no registry host", imageRef)
	}
	host := imageRef[:slash]
	rest := imageRef[slash+1:]
	if expectedHost != "" && !strings.EqualFold(host, expectedHost) {
		return "", "", fmt.Errorf("OCI reference %q host does not match local registry %q", imageRef, expectedHost)
	}
	if r, dg, ok := strings.Cut(rest, "@"); ok {
		return r, dg, nil
	}
	if r, tag, ok := strings.Cut(rest, ":"); ok {
		return r, tag, nil
	}
	return "", "", fmt.Errorf("OCI reference %q must include @sha256:digest or :tag", imageRef)
}

func extractOCILayer(blob []byte, mediaType, destDir string) error {
	// Support gzip-compressed layers (.tgz / .tar.gz) or raw tar layers.
	isGzip := strings.Contains(mediaType, "gzip") || (len(blob) >= 2 && blob[0] == 0x1f && blob[1] == 0x8b)
	if isGzip {
		gz, err := gzip.NewReader(bytes.NewReader(blob))
		if err != nil {
			return err
		}
		defer gz.Close()
		return extractTarStream(gz, destDir)
	}
	// Verify valid tar header before calling extractTarStream.
	tr := tar.NewReader(bytes.NewReader(blob))
	if _, err := tr.Next(); err != nil && err != io.EOF {
		return fmt.Errorf("unsupported non-tar OCI layer (%s): %w", mediaType, err)
	}
	return extractTarStream(bytes.NewReader(blob), destDir)
}

func sha256Digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ociError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"errors": []map[string]string{{"code": code, "message": msg}},
	})
}

// ImportDockerArchive streams a `docker save` / `podman save --format docker-archive` tarball
// into the persistent OCI registry store under every repo:tag listed in manifest.json.
func (r *OCIRegistry) ImportDockerArchive(tarPath string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer f.Close()

	blobsDir := filepath.Join(r.rootDir, "blobs", "sha256")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return err
	}

	type archiveEntry struct {
		digest string
		size   int64
	}
	var manifestBytes []byte
	configs := map[string]archiveEntry{}
	layers := map[string]archiveEntry{}

	// First pass: capture manifest.json, then re-scan or buffer small configs while streaming all regular files into temp blobs.
	tempBlobs := map[string]struct {
		tmpPath string
		rawHead [2]byte
	}{}
	cleanupTemps := func() {
		for _, tb := range tempBlobs {
			_ = os.Remove(tb.tmpPath)
		}
	}
	defer cleanupTemps()

	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("reading docker archive %s: %w", tarPath, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		if name == "manifest.json" {
			b, rErr := io.ReadAll(io.LimitReader(tr, 4<<20))
			if rErr != nil {
				return rErr
			}
			manifestBytes = b
			continue
		}
		tmpFile, cErr := os.CreateTemp(blobsDir, ".import-*")
		if cErr != nil {
			return cErr
		}
		var head [2]byte
		nHead, _ := io.ReadFull(tr, head[:])
		if _, wErr := tmpFile.Write(head[:nHead]); wErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpFile.Name())
			return wErr
		}
		if _, wErr := io.Copy(tmpFile, tr); wErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpFile.Name())
			return wErr
		}
		_ = tmpFile.Close()
		tempBlobs[name] = struct {
			tmpPath string
			rawHead [2]byte
		}{tmpPath: tmpFile.Name(), rawHead: head}
	}

	if len(manifestBytes) == 0 {
		return fmt.Errorf("docker archive %s missing manifest.json", tarPath)
	}
	var entries []struct {
		Config   string   `json:"Config"`
		RepoTags []string `json:"RepoTags"`
		Layers   []string `json:"Layers"`
	}
	if err := json.Unmarshal(manifestBytes, &entries); err != nil {
		return fmt.Errorf("parsing manifest.json in %s: %w", tarPath, err)
	}

	commitBlob := func(srcPath string, compressGzip bool) (string, int64, error) {
		src, err := os.Open(srcPath)
		if err != nil {
			return "", 0, err
		}
		defer src.Close()
		dst, err := os.CreateTemp(blobsDir, ".blob-*")
		if err != nil {
			return "", 0, err
		}
		dstPath := dst.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.Remove(dstPath)
			}
		}()
		h := sha256.New()
		mw := io.MultiWriter(dst, h)
		var size int64
		if compressGzip {
			cw := &countingWriter{w: mw}
			gz, _ := gzip.NewWriterLevel(cw, gzip.BestSpeed)
			if _, err := io.Copy(gz, src); err != nil {
				_ = gz.Close()
				_ = dst.Close()
				return "", 0, err
			}
			if err := gz.Close(); err != nil {
				_ = dst.Close()
				return "", 0, err
			}
			size = cw.n
		} else {
			n, err := io.Copy(mw, src)
			if err != nil {
				_ = dst.Close()
				return "", 0, err
			}
			size = n
		}
		if err := dst.Close(); err != nil {
			return "", 0, err
		}
		digestHex := hex.EncodeToString(h.Sum(nil))
		finalPath := filepath.Join(blobsDir, digestHex)
		if _, err := os.Stat(finalPath); err == nil {
			_ = os.Remove(dstPath)
		} else if err := os.Rename(dstPath, finalPath); err != nil {
			return "", 0, err
		}
		cleanup = false
		return "sha256:" + digestHex, size, nil
	}

	type ociDesc struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	}
	for _, ent := range entries {
		cfgName := strings.TrimPrefix(filepath.ToSlash(ent.Config), "./")
		cfgMeta, ok := configs[cfgName]
		if !ok {
			tb, exists := tempBlobs[cfgName]
			if !exists {
				return fmt.Errorf("missing config blob %s in %s", cfgName, tarPath)
			}
			dg, sz, cErr := commitBlob(tb.tmpPath, false)
			if cErr != nil {
				return cErr
			}
			cfgMeta = archiveEntry{digest: dg, size: sz}
			configs[cfgName] = cfgMeta
		}

		layerDescs := make([]ociDesc, 0, len(ent.Layers))
		for _, rawLayer := range ent.Layers {
			lName := strings.TrimPrefix(filepath.ToSlash(rawLayer), "./")
			lMeta, lOK := layers[lName]
			if !lOK {
				tb, exists := tempBlobs[lName]
				if !exists {
					return fmt.Errorf("missing layer blob %s in %s", lName, tarPath)
				}
				isGzip := tb.rawHead[0] == 0x1f && tb.rawHead[1] == 0x8b
				dg, sz, lErr := commitBlob(tb.tmpPath, !isGzip)
				if lErr != nil {
					return lErr
				}
				lMeta = archiveEntry{digest: dg, size: sz}
				layers[lName] = lMeta
			}
			layerDescs = append(layerDescs, ociDesc{
				MediaType: "application/vnd.docker.image.rootfs.diff.tar.gzip",
				Digest:    lMeta.digest,
				Size:      lMeta.size,
			})
		}

		const ctype = "application/vnd.docker.distribution.manifest.v2+json"
		mRaw, err := json.Marshal(struct {
			SchemaVersion int       `json:"schemaVersion"`
			MediaType     string    `json:"mediaType"`
			Config        ociDesc   `json:"config"`
			Layers        []ociDesc `json:"layers"`
		}{
			SchemaVersion: 2,
			MediaType:     ctype,
			Config: ociDesc{
				MediaType: "application/vnd.docker.container.image.v1+json",
				Digest:    cfgMeta.digest,
				Size:      cfgMeta.size,
			},
			Layers: layerDescs,
		})
		if err != nil {
			return err
		}
		mDigest := sha256Digest(mRaw)
		for _, rt := range ent.RepoTags {
			_, afterSlash, hasSlash := strings.Cut(rt, "/")
			pathAndTag := rt
			if hasSlash && (strings.Contains(rt[:strings.Index(rt, "/")], ".") || strings.Contains(rt[:strings.Index(rt, "/")], ":")) {
				pathAndTag = afterSlash
			}
			repo, tag, hasTag := strings.Cut(pathAndTag, ":")
			if !hasTag {
				repo = pathAndTag
				tag = "latest"
			}
			if err := r.putManifest(repo, tag, mDigest, ctype, mRaw); err != nil {
				return err
			}
		}
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	k, err := cw.w.Write(p)
	cw.n += int64(k)
	return k, err
}
