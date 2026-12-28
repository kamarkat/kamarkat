package emulator

import (
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultUpstreamNPMRegistry = "https://registry.npmjs.org"

// NPMRegistry serves a persistent local npm registry under stateDir/npm.
// Locally published packages are stored on disk and survive restarts;
// requests for packages or versions absent from the local store fall back to npmjs.
type NPMRegistry struct {
	rootDir     string
	upstreamURL string
	httpClient  *http.Client

	mu   sync.RWMutex
	url  string
	host string
	port int
}

// NewNPMRegistry creates or reloads a persistent npm registry backed by stateDir/npm.
func NewNPMRegistry(stateDir string) (*NPMRegistry, error) {
	return newNPMRegistryWithUpstream(stateDir, defaultUpstreamNPMRegistry, nil)
}

func newNPMRegistryWithUpstream(stateDir, upstreamURL string, client *http.Client) (*NPMRegistry, error) {
	rootDir := filepath.Join(stateDir, "npm", "packages")
	if err := os.MkdirAll(rootDir, 0o755); err != nil {
		return nil, fmt.Errorf("initializing npm registry storage: %w", err)
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &NPMRegistry{
		rootDir:     rootDir,
		upstreamURL: strings.TrimRight(upstreamURL, "/"),
		httpClient:  client,
	}, nil
}

// SetEndpoint records the bound scheme://host:port, host:port, and port after HTTP server start.
func (r *NPMRegistry) SetEndpoint(endpointURL string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.url = strings.TrimRight(endpointURL, "/")
	r.host = hostPortFromURL(endpointURL)
	if u, err := url.Parse(endpointURL); err == nil {
		if p, pErr := strconv.Atoi(u.Port()); pErr == nil {
			r.port = p
		}
	}
}

// URL returns the base URL of the npm registry (e.g. http://127.0.0.1:PORT).
func (r *NPMRegistry) URL() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.url
}

// Host returns host:port (e.g. 127.0.0.1:PORT).
func (r *NPMRegistry) Host() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.host
}

// Port returns the bound TCP port.
func (r *NPMRegistry) Port() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.port
}

func (r *NPMRegistry) requestBaseURL(req *http.Request) string {
	if req != nil && req.Host != "" {
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + req.Host
	}
	if u := r.URL(); u != "" {
		return u
	}
	return "http://127.0.0.1"
}

func (r *NPMRegistry) pkgDir(pkg string) string {
	// Encode scoped names (@scope/name -> @scope__name) safely on disk.
	safe := strings.ReplaceAll(pkg, "/", "__")
	return filepath.Join(r.rootDir, safe)
}

func isValidNPMPackageName(pkg string) bool {
	if pkg == "" || strings.Contains(pkg, "..") || strings.ContainsRune(pkg, '\\') {
		return false
	}
	if strings.HasPrefix(pkg, "@") {
		parts := strings.Split(pkg, "/")
		return len(parts) == 2 && len(parts[0]) > 1 && parts[1] != ""
	}
	return !strings.Contains(pkg, "/")
}

// Handler returns the HTTP handler implementing npm publish, tarball fetch, and packument fallback.
func (r *NPMRegistry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		rawPath := req.URL.EscapedPath()
		if rawPath == "" {
			rawPath = req.URL.Path
		}
		trimmed := strings.TrimPrefix(rawPath, "/")

		switch {
		case trimmed == "" || trimmed == "-/ping":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		case trimmed == "-/whoami":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"username":"kakt"}`))
			return
		case strings.HasPrefix(trimmed, "-/user/"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true,"id":"org.couchdb.user:kakt","token":"kakt-emu-npm-token"}`))
			return
		case strings.HasPrefix(trimmed, "-/"):
			r.proxyUpstream(w, req, rawPath)
			return
		}

		// Tarball routes: /<pkg>/-/<file> or /@scope/name/-/<file>
		if idx := strings.Index(trimmed, "/-/"); idx > 0 {
			pkgRaw := trimmed[:idx]
			fileRaw := trimmed[idx+len("/-/"):]
			pkg, err1 := url.PathUnescape(pkgRaw)
			tarFile, err2 := url.PathUnescape(fileRaw)
			if err1 != nil || err2 != nil || !isValidNPMPackageName(pkg) || tarFile == "" || strings.Contains(tarFile, "/") || strings.Contains(tarFile, "..") {
				http.Error(w, "invalid tarball path", http.StatusBadRequest)
				return
			}
			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				r.handleGetTarball(w, req, pkg, tarFile)
				return
			}
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		pkg, err := url.PathUnescape(trimmed)
		if err != nil {
			http.Error(w, "invalid package name", http.StatusBadRequest)
			return
		}
		// A version document: /<pkg>/<version-or-tag> (npm's registry API; Corepack resolves this way).
		if !isValidNPMPackageName(pkg) {
			if i := strings.LastIndex(pkg, "/"); i > 0 && isValidNPMPackageName(pkg[:i]) && pkg[i+1:] != "" &&
				(req.Method == http.MethodGet || req.Method == http.MethodHead) {
				r.handleGetVersion(w, req, pkg[:i], pkg[i+1:])
				return
			}
			http.Error(w, "invalid package name", http.StatusBadRequest)
			return
		}

		switch req.Method {
		case http.MethodPut:
			r.handlePublish(w, req, pkg)
		case http.MethodGet, http.MethodHead:
			r.handleGetPackument(w, req, pkg)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

func (r *NPMRegistry) handlePublish(w http.ResponseWriter, req *http.Request, pkg string) {
	body, err := io.ReadAll(io.LimitReader(req.Body, 128<<20))
	if err != nil {
		http.Error(w, "reading publish payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	pkgDir := r.pkgDir(pkg)
	tarDir := filepath.Join(pkgDir, "tarballs")
	if err := os.MkdirAll(tarDir, 0o755); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Persist attachments as tarballs.
	writtenTarballs := map[string][]byte{}
	if atts, ok := payload["_attachments"].(map[string]any); ok {
		for attName, rawAtt := range atts {
			attMap, ok := rawAtt.(map[string]any)
			if !ok {
				continue
			}
			b64, _ := attMap["data"].(string)
			if b64 == "" {
				continue
			}
			data, err := base64.StdEncoding.DecodeString(b64)
			if err != nil {
				http.Error(w, "decoding attachment "+attName+": "+err.Error(), http.StatusBadRequest)
				return
			}
			tarBase := path.Base(attName)
			if err := writeBytesAtomic(filepath.Join(tarDir, tarBase), data, 0o644); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			writtenTarballs[tarBase] = data
		}
	}

	existing := r.readLocalPackumentLocked(pkg)
	if existing == nil {
		existing = map[string]any{
			"_id":       pkg,
			"name":      pkg,
			"dist-tags": map[string]any{},
			"versions":  map[string]any{},
			"time":      map[string]any{},
		}
	}
	existingVersions, _ := existing["versions"].(map[string]any)
	if existingVersions == nil {
		existingVersions = map[string]any{}
		existing["versions"] = existingVersions
	}
	existingTags, _ := existing["dist-tags"].(map[string]any)
	if existingTags == nil {
		existingTags = map[string]any{}
		existing["dist-tags"] = existingTags
	}
	existingTime, _ := existing["time"].(map[string]any)
	if existingTime == nil {
		existingTime = map[string]any{}
		existing["time"] = existingTime
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	if _, ok := existingTime["created"]; !ok {
		existingTime["created"] = nowStr
	}
	existingTime["modified"] = nowStr

	baseURL := r.requestBaseURL(req)
	if newVersions, ok := payload["versions"].(map[string]any); ok {
		for ver, rawVer := range newVersions {
			verMap, ok := rawVer.(map[string]any)
			if !ok {
				continue
			}
			dist, _ := verMap["dist"].(map[string]any)
			if dist == nil {
				dist = map[string]any{}
				verMap["dist"] = dist
			}
			tarName := ""
			if tb, _ := dist["tarball"].(string); tb != "" {
				tarName = path.Base(tb)
			}
			if tarName == "" {
				basePkg := pkg
				if idx := strings.LastIndex(pkg, "/"); idx >= 0 {
					basePkg = pkg[idx+1:]
				}
				tarName = fmt.Sprintf("%s-%s.tgz", basePkg, ver)
			}
			dist["tarball"] = fmt.Sprintf("%s/%s/-/%s", baseURL, pkg, tarName)
			if data, ok := writtenTarballs[tarName]; ok {
				if _, hasShasum := dist["shasum"]; !hasShasum {
					sum1 := sha1.Sum(data)
					dist["shasum"] = hex.EncodeToString(sum1[:])
				}
				if _, hasIntegrity := dist["integrity"]; !hasIntegrity {
					sum512 := sha512.Sum512(data)
					dist["integrity"] = "sha512-" + base64.StdEncoding.EncodeToString(sum512[:])
				}
			}
			existingVersions[ver] = verMap
			existingTime[ver] = nowStr
		}
	}
	if newTags, ok := payload["dist-tags"].(map[string]any); ok {
		for tag, ver := range newTags {
			existingTags[tag] = ver
		}
	}
	if desc, ok := payload["description"].(string); ok && desc != "" {
		existing["description"] = desc
	}

	if err := writeJSONFileAtomic(filepath.Join(pkgDir, "metadata.json"), existing); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":  true,
		"id":  pkg,
		"rev": "1-" + nowStr,
	})
}

func (r *NPMRegistry) readLocalPackumentLocked(pkg string) map[string]any {
	raw, err := os.ReadFile(filepath.Join(r.pkgDir(pkg), "metadata.json"))
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return nil
	}
	return doc
}

func (r *NPMRegistry) handleGetTarball(w http.ResponseWriter, req *http.Request, pkg, tarFile string) {
	r.mu.RLock()
	tarPath := filepath.Join(r.pkgDir(pkg), "tarballs", tarFile)
	data, err := os.ReadFile(tarPath)
	r.mu.RUnlock()
	if err == nil {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if req.Method != http.MethodHead {
			_, _ = w.Write(data)
		}
		return
	}
	r.proxyUpstream(w, req, "/"+pkg+"/-/"+tarFile)
}

func (r *NPMRegistry) handleGetPackument(w http.ResponseWriter, req *http.Request, pkg string) {
	merged, status := r.packument(req, pkg)
	if merged == nil {
		writeNPMNotFound(w, status)
		return
	}
	writeNPMJSON(w, req, merged)
}

// handleGetVersion serves one version's document, by version or dist-tag, from the same merged packument.
func (r *NPMRegistry) handleGetVersion(w http.ResponseWriter, req *http.Request, pkg, ref string) {
	merged, status := r.packument(req, pkg)
	if merged == nil {
		writeNPMNotFound(w, status)
		return
	}
	versions, _ := merged["versions"].(map[string]any)
	if tags, ok := merged["dist-tags"].(map[string]any); ok {
		if v, ok := tags[ref].(string); ok {
			ref = v
		}
	}
	doc, ok := versions[ref].(map[string]any)
	if !ok {
		writeNPMNotFound(w, http.StatusNotFound)
		return
	}
	writeNPMJSON(w, req, doc)
}

// packument is pkg's document: the upstream's, its tarballs served from here, with locally published
// versions merged in; nil and the upstream's status when neither has it.
func (r *NPMRegistry) packument(req *http.Request, pkg string) (map[string]any, int) {
	baseURL := r.requestBaseURL(req)

	r.mu.RLock()
	localDoc := r.readLocalPackumentLocked(pkg)
	r.mu.RUnlock()

	upstreamDoc, upstreamStatus := r.fetchUpstreamPackument(req, pkg)
	if localDoc == nil && upstreamDoc == nil {
		return nil, upstreamStatus
	}

	merged := upstreamDoc
	if merged == nil {
		merged = localDoc
	} else {
		r.rewriteTarballBaseURLs(merged, baseURL)
		if localDoc != nil {
			mergePackuments(merged, localDoc)
		}
	}
	if localDoc != nil {
		r.reanchorLocalTarballs(merged, localDoc, baseURL, pkg)
	}
	return merged, http.StatusOK
}

func writeNPMNotFound(w http.ResponseWriter, status int) {
	if status == 0 || status == http.StatusOK {
		status = http.StatusNotFound
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"error":"Not found"}`))
}

func writeNPMJSON(w http.ResponseWriter, req *http.Request, doc map[string]any) {
	out, err := json.Marshal(doc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	if req.Method != http.MethodHead {
		_, _ = w.Write(out)
	}
}

func (r *NPMRegistry) fetchUpstreamPackument(req *http.Request, pkg string) (map[string]any, int) {
	if r.upstreamURL == "" {
		return nil, http.StatusNotFound
	}
	upURL := r.upstreamURL + "/" + pkg
	upReq, err := http.NewRequestWithContext(req.Context(), http.MethodGet, upURL, nil)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	if acc := req.Header.Get("Accept"); acc != "" {
		upReq.Header.Set("Accept", acc)
	}
	resp, err := r.httpClient.Do(upReq)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, http.StatusBadGateway
	}
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil, http.StatusBadGateway
	}
	return doc, http.StatusOK
}

func (r *NPMRegistry) rewriteTarballBaseURLs(doc map[string]any, baseURL string) {
	versions, _ := doc["versions"].(map[string]any)
	for _, rawVer := range versions {
		verMap, ok := rawVer.(map[string]any)
		if !ok {
			continue
		}
		dist, ok := verMap["dist"].(map[string]any)
		if !ok {
			continue
		}
		tb, _ := dist["tarball"].(string)
		if r.upstreamURL != "" && strings.HasPrefix(tb, r.upstreamURL+"/") {
			dist["tarball"] = baseURL + strings.TrimPrefix(tb, r.upstreamURL)
		}
	}
}

func (r *NPMRegistry) reanchorLocalTarballs(merged, localDoc map[string]any, baseURL, pkg string) {
	localVersions, _ := localDoc["versions"].(map[string]any)
	mergedVersions, _ := merged["versions"].(map[string]any)
	for ver := range localVersions {
		verMap, ok := mergedVersions[ver].(map[string]any)
		if !ok {
			continue
		}
		dist, ok := verMap["dist"].(map[string]any)
		if !ok {
			continue
		}
		tb, _ := dist["tarball"].(string)
		if tb == "" {
			continue
		}
		dist["tarball"] = fmt.Sprintf("%s/%s/-/%s", baseURL, pkg, path.Base(tb))
	}
}

func mergePackuments(dst, src map[string]any) {
	dstVersions, _ := dst["versions"].(map[string]any)
	if dstVersions == nil {
		dstVersions = map[string]any{}
		dst["versions"] = dstVersions
	}
	if srcVersions, ok := src["versions"].(map[string]any); ok {
		for k, v := range srcVersions {
			dstVersions[k] = v
		}
	}
	dstTags, _ := dst["dist-tags"].(map[string]any)
	if dstTags == nil {
		dstTags = map[string]any{}
		dst["dist-tags"] = dstTags
	}
	if srcTags, ok := src["dist-tags"].(map[string]any); ok {
		for k, v := range srcTags {
			dstTags[k] = v
		}
	}
	if srcTime, ok := src["time"].(map[string]any); ok {
		dstTime, _ := dst["time"].(map[string]any)
		if dstTime == nil {
			dstTime = map[string]any{}
			dst["time"] = dstTime
		}
		for k, v := range srcTime {
			dstTime[k] = v
		}
	}
}

func (r *NPMRegistry) proxyUpstream(w http.ResponseWriter, req *http.Request, rawPath string) {
	if r.upstreamURL == "" {
		http.NotFound(w, req)
		return
	}
	target := r.upstreamURL + rawPath
	if req.URL.RawQuery != "" {
		target += "?" + req.URL.RawQuery
	}
	upReq, err := http.NewRequestWithContext(req.Context(), req.Method, target, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if acc := req.Header.Get("Accept"); acc != "" {
		upReq.Header.Set("Accept", acc)
	}
	resp, err := r.httpClient.Do(upReq)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"Content-Type", "Content-Length", "Cache-Control", "ETag"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if req.Method != http.MethodHead {
		_, _ = io.Copy(w, resp.Body)
	}
}

func writeBytesAtomic(dst string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
