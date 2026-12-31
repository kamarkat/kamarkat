package emulator

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // YouTube's quota day is Pacific time on every host.
)

// The YouTube stand-in models Google's OAuth and the YouTube Data API operations
// a consumer uses — sign-in, a channel, resumable upload, video status, playlists —
// and the embedded player's IFrame API. It is a service contract, not a consumer
// model: it knows channels, grants, videos, playlists and upload sessions only.
// Every change is written through to <stateDir>/youtube, so restarts and backups
// keep it.

const (
	ytScopeUpload   = "https://www.googleapis.com/auth/youtube.upload"
	ytScopeYouTube  = "https://www.googleapis.com/auth/youtube"
	ytScopeForceSSL = "https://www.googleapis.com/auth/youtube.force-ssl"
	ytScopeReadonly = "https://www.googleapis.com/auth/youtube.readonly"
	ytScopePartner  = "https://www.googleapis.com/auth/youtubepartner"

	ytAccessTTL   = time.Hour
	ytCodeTTL     = 10 * time.Minute
	ytUploadPath  = "/upload/youtube/v3/videos"
	ytControlPath = "/__emu/youtube/"

	ytDefaultDailyUploads = 100
	ytDefaultDailyUnits   = 10000
	ytDefaultProcessing   = 3
)

// The scopes each operation accepts, as the Data API reference lists them.
var (
	ytReadScopes   = []string{ytScopeReadonly, ytScopeYouTube, ytScopeForceSSL, ytScopePartner}
	ytUploadScopes = []string{ytScopeUpload, ytScopeYouTube, ytScopeForceSSL, ytScopePartner}
	ytManageScopes = []string{ytScopeYouTube, ytScopeForceSSL, ytScopePartner}
	ytKnownScopes  = map[string]bool{
		ytScopeUpload: true, ytScopeYouTube: true, ytScopeForceSSL: true, ytScopeReadonly: true, ytScopePartner: true,
		"openid": true, "email": true, "profile": true,
		"https://www.googleapis.com/auth/userinfo.email": true, "https://www.googleapis.com/auth/userinfo.profile": true,
	}
)

type ytClient struct {
	Project string `json:"project"`
	ID      string `json:"id"`
	Secret  string `json:"secret"`
}

// ytGrant is one approval of a project's client by an account.
type ytGrant struct {
	ID      string    `json:"id"`
	Project string    `json:"project"`
	Account string    `json:"account"`
	Scopes  []string  `json:"scopes"`
	Revoked bool      `json:"revoked,omitempty"`
	Created time.Time `json:"created"`
}

type ytCode struct {
	Project     string    `json:"project"`
	Account     string    `json:"account"`
	Scopes      []string  `json:"scopes"`
	RedirectURI string    `json:"redirectUri"`
	Challenge   string    `json:"challenge,omitempty"`
	Method      string    `json:"method,omitempty"`
	Expires     time.Time `json:"expires"`
}

type ytAccess struct {
	Grant   string    `json:"grant"`
	Expires time.Time `json:"expires"`
}

type ytVideo struct {
	ID             string    `json:"id"`
	Channel        string    `json:"channel"`
	Project        string    `json:"project"`
	Title          string    `json:"title"`
	Description    string    `json:"description,omitempty"`
	Privacy        string    `json:"privacy"`
	Embeddable     bool      `json:"embeddable"`
	MimeType       string    `json:"mimeType"`
	Size           int64     `json:"size"`
	CompletedAt    time.Time `json:"completedAt"`
	InvalidFile    bool      `json:"invalidFile,omitempty"`
	FailProcessing bool      `json:"failProcessing,omitempty"`
}

type ytPlaylistItem struct {
	ID      string `json:"id"`
	VideoID string `json:"videoId"`
}

type ytPlaylist struct {
	ID          string           `json:"id"`
	Channel     string           `json:"channel"`
	Title       string           `json:"title"`
	Description string           `json:"description,omitempty"`
	Privacy     string           `json:"privacy"`
	Items       []ytPlaylistItem `json:"items"`
	Created     time.Time        `json:"created"`
}

// ytUpload is a resumable upload session. It outlives connections and restarts:
// its URI always resolves to the same bytes and, once complete, the same video.
type ytUpload struct {
	ID          string    `json:"id"`
	Grant       string    `json:"grant"`
	Channel     string    `json:"channel"`
	Project     string    `json:"project"`
	Total       int64     `json:"total"`
	Received    int64     `json:"received"`
	MimeType    string    `json:"mimeType"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Privacy     string    `json:"privacy"`
	Embeddable  bool      `json:"embeddable"`
	VideoID     string    `json:"videoId,omitempty"`
	Created     time.Time `json:"created"`
}

type ytQuota struct {
	Day     string `json:"day"`
	Uploads int    `json:"uploads"`
	Units   int    `json:"units"`
}

type ytState struct {
	Clients   map[string]*ytClient   `json:"clients"`
	Grants    map[string]*ytGrant    `json:"grants"`
	Codes     map[string]*ytCode     `json:"codes"`
	Access    map[string]*ytAccess   `json:"access"`
	Refresh   map[string]string      `json:"refresh"`
	Videos    map[string]*ytVideo    `json:"videos"`
	Playlists map[string]*ytPlaylist `json:"playlists"`
	Uploads   map[string]*ytUpload   `json:"uploads"`
	Quota     map[string]*ytQuota    `json:"quota"`
}

// YouTubeServer is the YouTube stand-in (capabilities.youtube).
type YouTubeServer struct {
	APIURL   string
	EmbedURL string

	mu         sync.Mutex
	dir        string
	projects   map[string]YouTubeProjectConfig
	accounts   map[string]YouTubeAccountConfig
	processing time.Duration
	pacific    *time.Location
	now        func() time.Time
	st         *ytState
}

func validateYouTubeConfig(cfg Config) error {
	y := cfg.YouTube
	if !cfg.Capabilities.YouTube {
		if len(y.Projects) > 0 || len(y.Accounts) > 0 {
			return fmt.Errorf("youtube: is declared but capabilities.youtube is off")
		}
		return nil
	}
	if len(y.Projects) == 0 {
		return fmt.Errorf("capabilities.youtube needs at least one youtube.projects[] entry")
	}
	seen := map[string]bool{}
	for i, p := range y.Projects {
		if !dbKeyPattern.MatchString(p.Name) {
			return fmt.Errorf("youtube.projects[%d].name %q must match ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$", i, p.Name)
		}
		if seen[p.Name] {
			return fmt.Errorf("youtube.projects[%d].name %q is declared twice", i, p.Name)
		}
		seen[p.Name] = true
		if p.DailyUploads < 0 || p.DailyUnits < 0 {
			return fmt.Errorf("youtube.projects[%d] has a negative quota", i)
		}
	}
	emails := map[string]bool{}
	for i, a := range y.Accounts {
		e := strings.ToLower(strings.TrimSpace(a.Email))
		if e == "" || !strings.Contains(e, "@") {
			return fmt.Errorf("youtube.accounts[%d].email %q is not an email address", i, a.Email)
		}
		if emails[e] {
			return fmt.Errorf("youtube.accounts[%d].email %q is declared twice", i, a.Email)
		}
		emails[e] = true
		if a.NoChannel && a.ChannelTitle != "" {
			return fmt.Errorf("youtube.accounts[%d] declares a channel title and noChannel", i)
		}
	}
	if y.ProcessingSeconds < 0 {
		return fmt.Errorf("youtube.processingSeconds must not be negative")
	}
	return nil
}

// StartYouTubeServer loads the stand-in's state from <stateDir>/youtube and
// ensures each declared project has its OAuth client.
func StartYouTubeServer(cfg Config, stateDir string) (*YouTubeServer, error) {
	if stateDir == "" {
		return nil, fmt.Errorf("the YouTube stand-in needs a state directory")
	}
	pacific, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return nil, fmt.Errorf("loading YouTube's quota time zone: %w", err)
	}
	s := &YouTubeServer{
		dir:        filepath.Join(stateDir, "youtube"),
		projects:   map[string]YouTubeProjectConfig{},
		accounts:   map[string]YouTubeAccountConfig{},
		processing: time.Duration(ytDefaultProcessing) * time.Second,
		pacific:    pacific,
		now:        time.Now,
	}
	if cfg.YouTube.ProcessingSeconds > 0 {
		s.processing = time.Duration(cfg.YouTube.ProcessingSeconds) * time.Second
	}
	for _, p := range cfg.YouTube.Projects {
		if p.DailyUploads == 0 {
			p.DailyUploads = ytDefaultDailyUploads
		}
		if p.DailyUnits == 0 {
			p.DailyUnits = ytDefaultDailyUnits
		}
		s.projects[p.Name] = p
	}
	for _, a := range cfg.YouTube.Accounts {
		a.Email = strings.ToLower(strings.TrimSpace(a.Email))
		s.accounts[a.Email] = a
	}
	for _, sub := range []string{"uploads", "videos", "clients"} {
		if err := os.MkdirAll(filepath.Join(s.dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	st := &ytState{}
	raw, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, st); err != nil {
			return nil, fmt.Errorf("reading the YouTube stand-in's state: %w", err)
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	s.st = st
	s.st.init()
	for name := range s.projects {
		if _, ok := s.st.Clients[name]; !ok {
			s.st.Clients[name] = &ytClient{Project: name, ID: ytRandom(12) + ".apps.googleusercontent.com", Secret: "GOCSPX-" + ytRandom(18)}
		}
	}
	if err := s.persistLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

func (st *ytState) init() {
	if st.Clients == nil {
		st.Clients = map[string]*ytClient{}
	}
	if st.Grants == nil {
		st.Grants = map[string]*ytGrant{}
	}
	if st.Codes == nil {
		st.Codes = map[string]*ytCode{}
	}
	if st.Access == nil {
		st.Access = map[string]*ytAccess{}
	}
	if st.Refresh == nil {
		st.Refresh = map[string]string{}
	}
	if st.Videos == nil {
		st.Videos = map[string]*ytVideo{}
	}
	if st.Playlists == nil {
		st.Playlists = map[string]*ytPlaylist{}
	}
	if st.Uploads == nil {
		st.Uploads = map[string]*ytUpload{}
	}
	if st.Quota == nil {
		st.Quota = map[string]*ytQuota{}
	}
}

func (s *YouTubeServer) persistLocked() error {
	return writeJSONFileAtomic(filepath.Join(s.dir, "state.json"), s.st)
}

// PublishClientFiles writes each project's OAuth client in Google's
// client_secret.json shape ("installed"), naming the stand-in's endpoints.
func (s *YouTubeServer) PublishClientFiles() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, c := range s.st.Clients {
		if _, declared := s.projects[name]; !declared {
			continue
		}
		doc := map[string]any{"installed": map[string]any{
			"client_id":     c.ID,
			"client_secret": c.Secret,
			"project_id":    name,
			"auth_uri":      s.APIURL + "/o/oauth2/v2/auth",
			"token_uri":     s.APIURL + "/token",
			"revoke_uri":    s.APIURL + "/revoke",
			"redirect_uris": []string{"http://localhost"},
		}}
		if err := writeJSONFileAtomic(filepath.Join(s.dir, "clients", name+".json"), doc); err != nil {
			return err
		}
	}
	return nil
}

// ClientFiles maps each declared project to its client file.
func (s *YouTubeServer) ClientFiles() map[string]string {
	out := map[string]string{}
	for name := range s.projects {
		out[name] = filepath.Join(s.dir, "clients", name+".json")
	}
	return out
}

// ChannelID is an account's channel id: stable for the account, "" without a channel.
func (s *YouTubeServer) channelOf(email string) string {
	a, ok := s.accounts[email]
	if !ok || a.NoChannel {
		return ""
	}
	sum := sha256.Sum256([]byte("youtube-channel:" + email))
	return "UC" + base64.RawURLEncoding.EncodeToString(sum[:])[:22]
}

func ytRandom(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func ytHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func ytHasAny(have []string, accepted []string) bool {
	for _, h := range have {
		for _, a := range accepted {
			if h == a {
				return true
			}
		}
	}
	return false
}

// ytError writes the Data API's error envelope.
func ytError(w http.ResponseWriter, code int, reason, domain, message string) {
	status := map[int]string{400: "INVALID_ARGUMENT", 401: "UNAUTHENTICATED", 403: "PERMISSION_DENIED", 404: "NOT_FOUND"}[code]
	writeJSONResp(w, code, map[string]any{"error": map[string]any{
		"code": code, "message": message, "status": status,
		"errors": []map[string]any{{"message": message, "domain": domain, "reason": reason}},
	}})
}

// ---- OAuth ----

func (s *YouTubeServer) clientByID(id string) *ytClient {
	for name, c := range s.st.Clients {
		if _, ok := s.projects[name]; ok && c.ID == id {
			return c
		}
	}
	return nil
}

var ytConsentPage = template.Must(template.New("consent").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>Sign in - Google Accounts</title></head>
<body>
<h1>Choose an account</h1>
<p>to continue to <b>{{.Project}}</b>, which wants to:</p>
<ul>{{range .Scopes}}<li>{{.}}</li>{{end}}</ul>
<form method="post" action="/o/oauth2/v2/auth">
{{range $k, $v := .Hidden}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
{{range .Accounts}}<button type="submit" name="account" value="{{.}}" data-account="{{.}}">{{.}}</button><br>{{end}}
<button type="submit" name="decision" value="deny" data-action="deny">Cancel</button>
</form>
</body></html>`))

func (s *YouTubeServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	client := s.clientByID(q.Get("client_id"))
	s.mu.Unlock()
	if client == nil {
		http.Error(w, "Error 401: invalid_client. The OAuth client was not found.", http.StatusUnauthorized)
		return
	}
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || !redirect.IsAbs() || (redirect.Scheme != "http" && redirect.Scheme != "https") {
		http.Error(w, "Error 400: redirect_uri_mismatch", http.StatusBadRequest)
		return
	}
	if q.Get("response_type") != "code" {
		http.Error(w, "Error 400: unsupported_response_type", http.StatusBadRequest)
		return
	}
	scopes := strings.Fields(q.Get("scope"))
	if len(scopes) == 0 {
		http.Error(w, "Error 400: invalid_request. Missing required parameter: scope", http.StatusBadRequest)
		return
	}
	for _, sc := range scopes {
		if !ytKnownScopes[sc] {
			http.Error(w, "Error 400: invalid_scope. Some requested scopes were invalid: "+sc, http.StatusBadRequest)
			return
		}
	}
	accounts := make([]string, 0, len(s.accounts))
	if hint := strings.ToLower(q.Get("login_hint")); hint != "" {
		if _, ok := s.accounts[hint]; ok {
			accounts = append(accounts, hint)
		}
	}
	if len(accounts) == 0 {
		for e := range s.accounts {
			accounts = append(accounts, e)
		}
		sort.Strings(accounts)
	}
	hidden := map[string]string{}
	for _, k := range []string{"client_id", "redirect_uri", "scope", "state", "code_challenge", "code_challenge_method"} {
		hidden[k] = q.Get(k)
	}
	hidden["decision"] = "allow"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ytConsentPage.Execute(w, map[string]any{"Project": client.Project, "Scopes": scopes, "Accounts": accounts, "Hidden": hidden})
}

func (s *YouTubeServer) handleConsent(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := r.PostForm
	redirect, err := url.Parse(f.Get("redirect_uri"))
	if err != nil || !redirect.IsAbs() {
		http.Error(w, "Error 400: redirect_uri_mismatch", http.StatusBadRequest)
		return
	}
	rq := redirect.Query()
	if st := f.Get("state"); st != "" {
		rq.Set("state", st)
	}
	account := strings.ToLower(f.Get("account"))
	s.mu.Lock()
	defer s.mu.Unlock()
	client := s.clientByID(f.Get("client_id"))
	_, known := s.accounts[account]
	if f.Get("decision") == "deny" || account == "" {
		rq.Set("error", "access_denied")
		redirect.RawQuery = rq.Encode()
		http.Redirect(w, r, redirect.String(), http.StatusFound)
		return
	}
	if client == nil || !known {
		http.Error(w, "Error 400: invalid_request", http.StatusBadRequest)
		return
	}
	code := "4/" + ytRandom(32)
	s.st.Codes[ytHash(code)] = &ytCode{
		Project: client.Project, Account: account, Scopes: strings.Fields(f.Get("scope")),
		RedirectURI: f.Get("redirect_uri"), Challenge: f.Get("code_challenge"), Method: f.Get("code_challenge_method"),
		Expires: s.now().Add(ytCodeTTL),
	}
	if err := s.persistLocked(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rq.Set("code", code)
	rq.Set("scope", f.Get("scope"))
	redirect.RawQuery = rq.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func ytOAuthError(w http.ResponseWriter, code int, kind, desc string) {
	writeJSONResp(w, code, map[string]string{"error": kind, "error_description": desc})
}

func (s *YouTubeServer) issueAccessLocked(grant string) (string, time.Time) {
	token := "ya29." + ytRandom(48)
	exp := s.now().Add(ytAccessTTL)
	s.st.Access[ytHash(token)] = &ytAccess{Grant: grant, Expires: exp}
	return token, exp
}

func (s *YouTubeServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		ytOAuthError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	f := r.PostForm
	s.mu.Lock()
	defer s.mu.Unlock()
	client := s.clientByID(f.Get("client_id"))
	if client == nil || f.Get("client_secret") != client.Secret {
		ytOAuthError(w, http.StatusUnauthorized, "invalid_client", "The OAuth client was not found.")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
		key := ytHash(f.Get("code"))
		c, ok := s.st.Codes[key]
		if !ok || c.Project != client.Project || s.now().After(c.Expires) {
			ytOAuthError(w, http.StatusBadRequest, "invalid_grant", "Malformed auth code.")
			return
		}
		delete(s.st.Codes, key)
		if f.Get("redirect_uri") != c.RedirectURI {
			_ = s.persistLocked()
			ytOAuthError(w, http.StatusBadRequest, "redirect_uri_mismatch", "Bad Request")
			return
		}
		if c.Challenge != "" {
			verifier := f.Get("code_verifier")
			want := verifier
			if c.Method == "S256" {
				sum := sha256.Sum256([]byte(verifier))
				want = base64.RawURLEncoding.EncodeToString(sum[:])
			}
			if verifier == "" || want != c.Challenge {
				_ = s.persistLocked()
				ytOAuthError(w, http.StatusBadRequest, "invalid_grant", "Invalid code verifier.")
				return
			}
		}
		g := &ytGrant{ID: ytRandom(12), Project: c.Project, Account: c.Account, Scopes: c.Scopes, Created: s.now()}
		s.st.Grants[g.ID] = g
		access, exp := s.issueAccessLocked(g.ID)
		refresh := "1//" + ytRandom(48)
		s.st.Refresh[ytHash(refresh)] = g.ID
		if err := s.persistLocked(); err != nil {
			ytOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"access_token": access, "expires_in": int(exp.Sub(s.now()).Seconds()), "refresh_token": refresh,
			"scope": strings.Join(g.Scopes, " "), "token_type": "Bearer",
		})
	case "refresh_token":
		gid, ok := s.st.Refresh[ytHash(f.Get("refresh_token"))]
		g := s.st.Grants[gid]
		if !ok || g == nil || g.Revoked || g.Project != client.Project {
			ytOAuthError(w, http.StatusBadRequest, "invalid_grant", "Token has been expired or revoked.")
			return
		}
		access, exp := s.issueAccessLocked(g.ID)
		if err := s.persistLocked(); err != nil {
			ytOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"access_token": access, "expires_in": int(exp.Sub(s.now()).Seconds()),
			"scope": strings.Join(g.Scopes, " "), "token_type": "Bearer",
		})
	default:
		ytOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "Invalid grant_type: "+f.Get("grant_type"))
	}
}

// revokeLocked revokes an account's approval of a project's client: every grant
// it made, with all their access and refresh tokens, as Google does.
func (s *YouTubeServer) revokeLocked(project, account string) {
	for _, g := range s.st.Grants {
		if g.Project == project && g.Account == account {
			g.Revoked = true
		}
	}
}

func (s *YouTubeServer) handleRevoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	token := r.Form.Get("token")
	s.mu.Lock()
	defer s.mu.Unlock()
	var gid string
	if a, ok := s.st.Access[ytHash(token)]; ok {
		gid = a.Grant
	} else if id, ok := s.st.Refresh[ytHash(token)]; ok {
		gid = id
	}
	g := s.st.Grants[gid]
	if g == nil || g.Revoked {
		ytOAuthError(w, http.StatusBadRequest, "invalid_token", "Token expired or revoked")
		return
	}
	s.revokeLocked(g.Project, g.Account)
	if err := s.persistLocked(); err != nil {
		ytOAuthError(w, http.StatusInternalServerError, "server_error", err.Error())
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{})
}

// ---- Data API ----

type ytCaller struct {
	grant   *ytGrant
	channel string
}

// authLocked resolves the bearer token to its live grant, or writes 401.
func (s *YouTubeServer) authLocked(w http.ResponseWriter, r *http.Request) (*ytCaller, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	a := s.st.Access[ytHash(strings.TrimSpace(token))]
	if !ok || a == nil || s.now().After(a.Expires) {
		ytError(w, http.StatusUnauthorized, "authError", "global", "Request had invalid authentication credentials.")
		return nil, false
	}
	g := s.st.Grants[a.Grant]
	if g == nil || g.Revoked {
		ytError(w, http.StatusUnauthorized, "authError", "global", "Request had invalid authentication credentials.")
		return nil, false
	}
	return &ytCaller{grant: g, channel: s.channelOf(g.Account)}, true
}

func (s *YouTubeServer) scopeLocked(w http.ResponseWriter, c *ytCaller, accepted []string) bool {
	if !ytHasAny(c.grant.Scopes, accepted) {
		ytError(w, http.StatusForbidden, "insufficientPermissions", "global", "Request had insufficient authentication scopes.")
		return false
	}
	return true
}

func (s *YouTubeServer) quotaLocked(project string) *ytQuota {
	day := s.now().In(s.pacific).Format("2006-01-02")
	q := s.st.Quota[project]
	if q == nil || q.Day != day {
		q = &ytQuota{Day: day}
		s.st.Quota[project] = q
	}
	return q
}

// chargeLocked spends units of the project's daily quota, or writes quotaExceeded.
func (s *YouTubeServer) chargeLocked(w http.ResponseWriter, project string, units int) bool {
	q := s.quotaLocked(project)
	if q.Units+units > s.projects[project].DailyUnits {
		ytError(w, http.StatusForbidden, "quotaExceeded", "youtube.quota", "The request cannot be completed because you have exceeded your quota.")
		return false
	}
	q.Units += units
	return true
}

func (s *YouTubeServer) handleChannels(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytReadScopes) || !s.chargeLocked(w, c.grant.Project, 1) {
		return
	}
	_ = s.persistLocked()
	if r.URL.Query().Get("mine") != "true" {
		ytError(w, http.StatusBadRequest, "missingRequiredParameter", "youtube.parameter", "No filter selected. Expected one of: mine.")
		return
	}
	items := []any{}
	if c.channel != "" {
		a := s.accounts[c.grant.Account]
		title := a.ChannelTitle
		if title == "" {
			title = strings.Split(a.Email, "@")[0]
		}
		items = append(items, map[string]any{"kind": "youtube#channel", "id": c.channel, "snippet": map[string]any{"title": title}})
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"kind": "youtube#channelListResponse", "pageInfo": map[string]int{"totalResults": len(items)}, "items": items})
}

// processingLocked is a video's upload and processing status, derived from when
// its upload completed: deterministic, and the same after a restart.
func (s *YouTubeServer) processingLocked(v *ytVideo) (uploadStatus, processingStatus, failure string) {
	switch {
	case v.InvalidFile:
		return "failed", "failed", "invalidFile"
	case s.now().Before(v.CompletedAt.Add(s.processing)):
		return "uploaded", "processing", ""
	case v.FailProcessing:
		return "failed", "failed", "other"
	default:
		return "processed", "succeeded", ""
	}
}

func (s *YouTubeServer) videoResourceLocked(v *ytVideo, owner bool, parts map[string]bool) map[string]any {
	upload, processing, failure := s.processingLocked(v)
	out := map[string]any{"kind": "youtube#video", "etag": ytHash(v.ID + upload)[:27], "id": v.ID}
	if parts["snippet"] {
		out["snippet"] = map[string]any{"title": v.Title, "description": v.Description, "channelId": v.Channel, "publishedAt": v.CompletedAt.UTC().Format(time.RFC3339)}
	}
	if parts["status"] {
		st := map[string]any{"uploadStatus": upload, "privacyStatus": v.Privacy, "embeddable": v.Embeddable}
		if failure != "" {
			st["failureReason"] = failure
		}
		out["status"] = st
	}
	if parts["processingDetails"] && owner {
		pd := map[string]any{"processingStatus": processing}
		if failure != "" {
			pd["processingFailureReason"] = failure
		}
		out["processingDetails"] = pd
	}
	return out
}

func ytParts(r *http.Request) map[string]bool {
	parts := map[string]bool{}
	for _, p := range strings.Split(r.URL.Query().Get("part"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			parts[p] = true
		}
	}
	return parts
}

func (s *YouTubeServer) handleVideosList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytReadScopes) || !s.chargeLocked(w, c.grant.Project, 1) {
		return
	}
	_ = s.persistLocked()
	parts := ytParts(r)
	items := []any{}
	for _, id := range strings.Split(r.URL.Query().Get("id"), ",") {
		v := s.st.Videos[strings.TrimSpace(id)]
		if v == nil {
			continue
		}
		owner := c.channel != "" && v.Channel == c.channel
		if !owner && v.Privacy == "private" {
			continue
		}
		items = append(items, s.videoResourceLocked(v, owner, parts))
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"kind": "youtube#videoListResponse", "pageInfo": map[string]int{"totalResults": len(items)}, "items": items})
}

func (s *YouTubeServer) uploadURI(id string) string {
	return s.APIURL + ytUploadPath + "?uploadType=resumable&upload_id=" + url.QueryEscape(id)
}

func (s *YouTubeServer) handleUploadStart(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("uploadType") != "resumable" {
		ytError(w, http.StatusBadRequest, "invalidParameter", "global", "Only resumable uploads are supported.")
		return
	}
	var body struct {
		Snippet struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"snippet"`
		Status struct {
			PrivacyStatus string `json:"privacyStatus"`
			Embeddable    *bool  `json:"embeddable"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		ytError(w, http.StatusBadRequest, "parseError", "global", "Parse Error")
		return
	}
	total, err := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
	if err != nil || total <= 0 {
		ytError(w, http.StatusBadRequest, "invalidParameter", "global", "X-Upload-Content-Length must name the video's size.")
		return
	}
	mime := r.Header.Get("X-Upload-Content-Type")
	if mime == "" {
		mime = "video/*"
	}
	if !strings.HasPrefix(mime, "video/") && mime != "application/octet-stream" {
		ytError(w, http.StatusBadRequest, "invalidVideoMetadata", "youtube.video", "The content type is not a video.")
		return
	}
	privacy := body.Status.PrivacyStatus
	if privacy == "" {
		privacy = "public"
	}
	if privacy != "public" && privacy != "unlisted" && privacy != "private" {
		ytError(w, http.StatusBadRequest, "invalidVideoMetadata", "youtube.video", "The privacy status is not valid.")
		return
	}
	if strings.TrimSpace(body.Snippet.Title) == "" {
		ytError(w, http.StatusBadRequest, "invalidTitle", "youtube.video", "The video title is empty.")
		return
	}
	embeddable := true
	if body.Status.Embeddable != nil {
		embeddable = *body.Status.Embeddable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytUploadScopes) {
		return
	}
	if c.channel == "" {
		ytError(w, http.StatusUnauthorized, "youtubeSignupRequired", "youtube.header", "The account has no YouTube channel.")
		return
	}
	q := s.quotaLocked(c.grant.Project)
	if q.Uploads >= s.projects[c.grant.Project].DailyUploads {
		ytError(w, http.StatusForbidden, "quotaExceeded", "youtube.quota", "The request cannot be completed because you have exceeded your quota.")
		return
	}
	q.Uploads++
	u := &ytUpload{
		ID: ytRandom(24), Grant: c.grant.ID, Channel: c.channel, Project: c.grant.Project, Total: total, MimeType: mime,
		Title: body.Snippet.Title, Description: body.Snippet.Description, Privacy: privacy, Embeddable: embeddable, Created: s.now(),
	}
	s.st.Uploads[u.ID] = u
	if err := s.persistLocked(); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	w.Header().Set("Location", s.uploadURI(u.ID))
	w.WriteHeader(http.StatusOK)
}

// parseContentRange reads "bytes a-b/total" or "bytes */total".
func parseContentRange(h string) (start, end, total int64, query bool, err error) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(h), "bytes ")
	if !ok {
		return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
	}
	rng, tot, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
	}
	total = -1
	if tot != "*" {
		if total, err = strconv.ParseInt(tot, 10, 64); err != nil {
			return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
		}
	}
	if rng == "*" {
		return 0, 0, total, true, nil
	}
	a, b, ok := strings.Cut(rng, "-")
	if !ok {
		return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
	}
	if start, err = strconv.ParseInt(a, 10, 64); err != nil {
		return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
	}
	if end, err = strconv.ParseInt(b, 10, 64); err != nil || end < start {
		return 0, 0, 0, false, fmt.Errorf("invalid Content-Range %q", h)
	}
	return start, end, total, false, nil
}

func (s *YouTubeServer) partPath(id string) string {
	return filepath.Join(s.dir, "uploads", id+".part")
}
func (s *YouTubeServer) videoPath(id string) string { return filepath.Join(s.dir, "videos", id) }

func (s *YouTubeServer) incomplete(w http.ResponseWriter, u *ytUpload) {
	if u.Received > 0 {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", u.Received-1))
	}
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusPermanentRedirect) // 308 Resume Incomplete
}

// ytVideoSignature reports whether the bytes start as a WebM/Matroska or an
// ISO BMFF (MP4/MOV) file: anything else fails processing as an invalid file.
func ytVideoSignature(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 12)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	if len(head) >= 4 && head[0] == 0x1A && head[1] == 0x45 && head[2] == 0xDF && head[3] == 0xA3 {
		return true
	}
	return len(head) >= 8 && string(head[4:8]) == "ftyp"
}

func (s *YouTubeServer) handleUploadChunk(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("upload_id")
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok {
		return
	}
	u := s.st.Uploads[id]
	if u == nil || u.Channel != c.channel || u.Project != c.grant.Project {
		ytError(w, http.StatusNotFound, "notFound", "global", "The upload session was not found.")
		return
	}
	owner := true
	if u.VideoID != "" {
		writeJSONResp(w, http.StatusOK, s.videoResourceLocked(s.st.Videos[u.VideoID], owner, map[string]bool{"snippet": true, "status": true}))
		return
	}
	var start, end, total int64
	query := false
	if h := r.Header.Get("Content-Range"); h != "" {
		var err error
		if start, end, total, query, err = parseContentRange(h); err != nil {
			ytError(w, http.StatusBadRequest, "invalidParameter", "global", err.Error())
			return
		}
	} else {
		if r.ContentLength <= 0 {
			ytError(w, http.StatusBadRequest, "invalidParameter", "global", "A chunk needs Content-Range or Content-Length.")
			return
		}
		start, end, total = 0, r.ContentLength-1, r.ContentLength
	}
	if total >= 0 && total != u.Total {
		ytError(w, http.StatusBadRequest, "invalidParameter", "global", "Content-Range's total differs from the upload's size.")
		return
	}
	if query {
		s.incomplete(w, u)
		return
	}
	if start != u.Received || end >= u.Total {
		// Not the next bytes: the client learns where to resume.
		s.incomplete(w, u)
		return
	}
	f, err := os.OpenFile(s.partPath(u.ID), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	if err := f.Truncate(u.Received); err != nil {
		f.Close()
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	if _, err := f.Seek(u.Received, io.SeekStart); err != nil {
		f.Close()
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	want := end - start + 1
	n, copyErr := io.Copy(f, io.LimitReader(r.Body, want))
	syncErr := f.Sync()
	f.Close()
	if syncErr != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", syncErr.Error())
		return
	}
	// Bytes that reached the disk count even when the connection broke: the client
	// asks the session URI where to resume.
	u.Received += n
	if err := s.persistLocked(); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	if copyErr != nil || n < want || u.Received < u.Total {
		s.incomplete(w, u)
		return
	}
	v := &ytVideo{
		ID: ytRandom(8)[:11], Channel: u.Channel, Project: u.Project, Title: u.Title, Description: u.Description,
		Privacy: u.Privacy, Embeddable: u.Embeddable, MimeType: u.MimeType, Size: u.Total, CompletedAt: s.now(),
		InvalidFile: !ytVideoSignature(s.partPath(u.ID)),
	}
	if err := os.Rename(s.partPath(u.ID), s.videoPath(v.ID)); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	s.st.Videos[v.ID] = v
	u.VideoID = v.ID
	if err := s.persistLocked(); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	writeJSONResp(w, http.StatusOK, s.videoResourceLocked(v, owner, map[string]bool{"snippet": true, "status": true}))
}

func (s *YouTubeServer) playlistResource(p *ytPlaylist) map[string]any {
	return map[string]any{
		"kind": "youtube#playlist", "id": p.ID,
		"snippet":        map[string]any{"title": p.Title, "description": p.Description, "channelId": p.Channel, "publishedAt": p.Created.UTC().Format(time.RFC3339)},
		"status":         map[string]any{"privacyStatus": p.Privacy},
		"contentDetails": map[string]any{"itemCount": len(p.Items)},
	}
}

func (s *YouTubeServer) handlePlaylistsInsert(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Snippet struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"snippet"`
		Status struct {
			PrivacyStatus string `json:"privacyStatus"`
		} `json:"status"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		ytError(w, http.StatusBadRequest, "parseError", "global", "Parse Error")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytManageScopes) {
		return
	}
	if c.channel == "" {
		ytError(w, http.StatusUnauthorized, "youtubeSignupRequired", "youtube.header", "The account has no YouTube channel.")
		return
	}
	if strings.TrimSpace(body.Snippet.Title) == "" {
		ytError(w, http.StatusBadRequest, "playlistTitleRequired", "youtube.playlist", "The playlist title is empty.")
		return
	}
	privacy := body.Status.PrivacyStatus
	if privacy == "" {
		privacy = "private"
	}
	if privacy != "public" && privacy != "unlisted" && privacy != "private" {
		ytError(w, http.StatusBadRequest, "invalidPlaylistSnippet", "youtube.playlist", "The privacy status is not valid.")
		return
	}
	if !s.chargeLocked(w, c.grant.Project, 50) {
		return
	}
	p := &ytPlaylist{ID: "PL" + ytRandom(24)[:32], Channel: c.channel, Title: body.Snippet.Title, Description: body.Snippet.Description, Privacy: privacy, Items: []ytPlaylistItem{}, Created: s.now()}
	s.st.Playlists[p.ID] = p
	if err := s.persistLocked(); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	writeJSONResp(w, http.StatusOK, s.playlistResource(p))
}

func (s *YouTubeServer) handlePlaylistsList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytReadScopes) || !s.chargeLocked(w, c.grant.Project, 1) {
		return
	}
	_ = s.persistLocked()
	items := []any{}
	q := r.URL.Query()
	for _, p := range s.sortedPlaylistsLocked() {
		switch {
		case q.Get("mine") == "true" && p.Channel == c.channel && c.channel != "":
		case q.Get("id") != "" && ytContains(strings.Split(q.Get("id"), ","), p.ID) && (p.Channel == c.channel || p.Privacy != "private"):
		default:
			continue
		}
		items = append(items, s.playlistResource(p))
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"kind": "youtube#playlistListResponse", "pageInfo": map[string]int{"totalResults": len(items)}, "items": items})
}

func ytContains(list []string, v string) bool {
	for _, x := range list {
		if strings.TrimSpace(x) == v {
			return true
		}
	}
	return false
}

func (s *YouTubeServer) sortedPlaylistsLocked() []*ytPlaylist {
	out := make([]*ytPlaylist, 0, len(s.st.Playlists))
	for _, p := range s.st.Playlists {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.Before(out[j].Created) })
	return out
}

func (s *YouTubeServer) itemResource(p *ytPlaylist, i int) map[string]any {
	it := p.Items[i]
	title := ""
	if v := s.st.Videos[it.VideoID]; v != nil {
		title = v.Title
	}
	return map[string]any{"kind": "youtube#playlistItem", "id": it.ID, "snippet": map[string]any{
		"playlistId": p.ID, "position": i, "title": title, "channelId": p.Channel,
		"resourceId": map[string]any{"kind": "youtube#video", "videoId": it.VideoID},
	}}
}

func (s *YouTubeServer) handlePlaylistItemsInsert(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Snippet struct {
			PlaylistID string `json:"playlistId"`
			ResourceID struct {
				Kind    string `json:"kind"`
				VideoID string `json:"videoId"`
			} `json:"resourceId"`
		} `json:"snippet"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		ytError(w, http.StatusBadRequest, "parseError", "global", "Parse Error")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytManageScopes) {
		return
	}
	p := s.st.Playlists[body.Snippet.PlaylistID]
	if p == nil || (p.Channel != c.channel && p.Privacy == "private") {
		ytError(w, http.StatusNotFound, "playlistNotFound", "youtube.playlistItem", "The playlist was not found.")
		return
	}
	if p.Channel != c.channel {
		ytError(w, http.StatusForbidden, "playlistItemsNotAccessible", "youtube.playlistItem", "The request is not properly authorized to insert into this playlist.")
		return
	}
	if body.Snippet.ResourceID.Kind != "youtube#video" {
		ytError(w, http.StatusBadRequest, "invalidResourceId", "youtube.playlistItem", "The resource is not a video.")
		return
	}
	v := s.st.Videos[body.Snippet.ResourceID.VideoID]
	if v == nil || (v.Channel != c.channel && v.Privacy == "private") {
		ytError(w, http.StatusNotFound, "videoNotFound", "youtube.playlistItem", "The video was not found.")
		return
	}
	if !s.chargeLocked(w, c.grant.Project, 50) {
		return
	}
	p.Items = append(p.Items, ytPlaylistItem{ID: ytRandom(24), VideoID: v.ID})
	if err := s.persistLocked(); err != nil {
		ytError(w, http.StatusInternalServerError, "backendError", "global", err.Error())
		return
	}
	writeJSONResp(w, http.StatusOK, s.itemResource(p, len(p.Items)-1))
}

func (s *YouTubeServer) handlePlaylistItemsList(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.authLocked(w, r)
	if !ok || !s.scopeLocked(w, c, ytReadScopes) || !s.chargeLocked(w, c.grant.Project, 1) {
		return
	}
	_ = s.persistLocked()
	p := s.st.Playlists[r.URL.Query().Get("playlistId")]
	if p == nil || (p.Channel != c.channel && p.Privacy == "private") {
		ytError(w, http.StatusNotFound, "playlistNotFound", "youtube.playlistItem", "The playlist was not found.")
		return
	}
	items := []any{}
	for i := range p.Items {
		items = append(items, s.itemResource(p, i))
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"kind": "youtube#playlistItemListResponse", "pageInfo": map[string]int{"totalResults": len(items)}, "items": items})
}

// APIHandler serves Google's OAuth endpoints and the Data API operations.
func (s *YouTubeServer) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /o/oauth2/v2/auth", s.handleAuthorize)
	mux.HandleFunc("POST /o/oauth2/v2/auth", s.handleConsent)
	mux.HandleFunc("POST /token", s.handleToken)
	mux.HandleFunc("POST /revoke", s.handleRevoke)
	mux.HandleFunc("GET /youtube/v3/channels", s.handleChannels)
	mux.HandleFunc("GET /youtube/v3/videos", s.handleVideosList)
	mux.HandleFunc("POST "+ytUploadPath, s.handleUploadStart)
	mux.HandleFunc("PUT "+ytUploadPath, s.handleUploadChunk)
	mux.HandleFunc("POST /youtube/v3/playlists", s.handlePlaylistsInsert)
	mux.HandleFunc("GET /youtube/v3/playlists", s.handlePlaylistsList)
	mux.HandleFunc("POST /youtube/v3/playlistItems", s.handlePlaylistItemsInsert)
	mux.HandleFunc("GET /youtube/v3/playlistItems", s.handlePlaylistItemsList)
	return mux
}

// ---- Embedded player ----

// playableLocked is the IFrame API error a video's embed reports, or 0 when it plays.
func (s *YouTubeServer) playableLocked(v *ytVideo) int {
	if v == nil || v.Privacy == "private" {
		return 100
	}
	if !v.Embeddable {
		return 101
	}
	switch _, processing, _ := s.processingLocked(v); processing {
	case "succeeded":
		return 0
	case "processing":
		return 5
	default:
		return 100
	}
}

const ytIframeAPI = `(function () {
  if (window.YT && window.YT.Player) return;
  var ORIGIN = %q;
  var PlayerState = { UNSTARTED: -1, ENDED: 0, PLAYING: 1, PAUSED: 2, BUFFERING: 3, CUED: 5 };
  var nextId = 1;
  function Player(el, opts) {
    opts = opts || {};
    var host = typeof el === 'string' ? document.getElementById(el) : el;
    if (!host) throw new Error('YT.Player: no element ' + el);
    var self = this;
    this.id = nextId++;
    this._state = PlayerState.UNSTARTED;
    this._time = 0; this._duration = 0; this._muted = false;
    this._events = opts.events || {};
    var vars = opts.playerVars || {};
    var qs = 'enablejsapi=1&widgetid=' + this.id + '&origin=' + encodeURIComponent(location.origin);
    Object.keys(vars).forEach(function (k) { qs += '&' + encodeURIComponent(k) + '=' + encodeURIComponent(vars[k]); });
    var frame = document.createElement('iframe');
    frame.id = host.id || ('widget' + this.id);
    frame.width = opts.width || 640; frame.height = opts.height || 390;
    frame.setAttribute('frameborder', '0');
    frame.setAttribute('allow', 'autoplay; encrypted-media; fullscreen');
    frame.src = ORIGIN + '/embed/' + encodeURIComponent(opts.videoId || '') + '?' + qs;
    host.parentNode.replaceChild(frame, host);
    this._frame = frame;
    this._onMessage = function (e) {
      if (e.source !== frame.contentWindow || e.origin !== ORIGIN) return;
      var m; try { m = JSON.parse(e.data); } catch (_) { return; }
      if (m.event === 'onReady') { self._fire('onReady'); }
      else if (m.event === 'onStateChange') { self._state = m.info; self._fire('onStateChange', m.info); }
      else if (m.event === 'onError') { self._fire('onError', m.info); }
      else if (m.event === 'infoDelivery' && m.info) {
        if (typeof m.info.currentTime === 'number') self._time = m.info.currentTime;
        if (typeof m.info.duration === 'number') self._duration = m.info.duration;
        if (typeof m.info.muted === 'boolean') self._muted = m.info.muted;
      }
    };
    window.addEventListener('message', this._onMessage);
    frame.addEventListener('load', function () { self._post({ event: 'listening', id: self.id }); });
  }
  Player.prototype._fire = function (name, data) {
    var fn = this._events[name];
    if (typeof fn === 'function') fn({ target: this, data: data });
  };
  Player.prototype._post = function (msg) {
    if (this._frame && this._frame.contentWindow) this._frame.contentWindow.postMessage(JSON.stringify(msg), ORIGIN);
  };
  Player.prototype._command = function (func, args) { this._post({ event: 'command', func: func, args: args || [], id: this.id }); };
  Player.prototype.playVideo = function () { this._command('playVideo'); };
  Player.prototype.pauseVideo = function () { this._command('pauseVideo'); };
  Player.prototype.stopVideo = function () { this._command('stopVideo'); };
  Player.prototype.seekTo = function (s, allow) { this._command('seekTo', [s, allow]); };
  Player.prototype.mute = function () { this._muted = true; this._command('mute'); };
  Player.prototype.unMute = function () { this._muted = false; this._command('unMute'); };
  Player.prototype.isMuted = function () { return this._muted; };
  Player.prototype.getCurrentTime = function () { return this._time; };
  Player.prototype.getDuration = function () { return this._duration; };
  Player.prototype.getPlayerState = function () { return this._state; };
  Player.prototype.getIframe = function () { return this._frame; };
  Player.prototype.destroy = function () {
    window.removeEventListener('message', this._onMessage);
    if (this._frame && this._frame.parentNode) this._frame.parentNode.removeChild(this._frame);
    this._frame = null;
  };
  var readyFns = [];
  window.YT = { Player: Player, PlayerState: PlayerState, loaded: 1,
    ready: function (fn) { readyFns.push(fn); setTimeout(function () { while (readyFns.length) readyFns.shift()(); }, 0); } };
  setTimeout(function () { if (typeof window.onYouTubeIframeAPIReady === 'function') window.onYouTubeIframeAPIReady(); }, 0);
})();
`

var ytEmbedPage = template.Must(template.New("embed").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><title>{{.Title}}</title>
<style>html,body{margin:0;height:100%;background:#000;color:#fff;font-family:sans-serif}video{width:100%;height:100%}#unavailable{display:flex;align-items:center;justify-content:center;height:100%}</style></head>
<body>
{{if .Error}}<div id="unavailable" data-error="{{.Error}}">Video unavailable</div>{{else}}<video id="v" src="{{.Media}}" playsinline preload="metadata"{{if .Autoplay}} autoplay{{end}}{{if .Controls}} controls{{end}}></video>{{end}}
<script>
(function () {
  var ERROR = {{.Error}};
  var parentOrigin = null, widget = null;
  var v = document.getElementById('v');
  function post(msg) { if (parentOrigin) { msg.id = widget; window.parent.postMessage(JSON.stringify(msg), parentOrigin); } }
  function state(n) { post({ event: 'onStateChange', info: n }); }
  function info() { if (v) post({ event: 'infoDelivery', info: { currentTime: v.currentTime, duration: isFinite(v.duration) ? v.duration : 0, muted: v.muted } }); }
  window.addEventListener('message', function (e) {
    var m; try { m = JSON.parse(e.data); } catch (_) { return; }
    if (m.event === 'listening') {
      var wanted = {{.Origin}};
      if (wanted && e.origin !== wanted) return;
      parentOrigin = e.origin; widget = m.id;
      if (ERROR) { post({ event: 'onError', info: ERROR }); return; }
      var ready = function () { info(); post({ event: 'onReady' }); };
      if (v.readyState >= 1) ready(); else v.addEventListener('loadedmetadata', ready, { once: true });
      return;
    }
    if (m.event !== 'command' || e.origin !== parentOrigin || !v) return;
    var a = m.args || [];
    if (m.func === 'playVideo') v.play();
    else if (m.func === 'pauseVideo') v.pause();
    else if (m.func === 'stopVideo') { v.pause(); v.currentTime = 0; state(-1); }
    else if (m.func === 'seekTo') v.currentTime = Number(a[0]) || 0;
    else if (m.func === 'mute') v.muted = true;
    else if (m.func === 'unMute') v.muted = false;
    info();
  });
  if (v) {
    v.addEventListener('playing', function () { state(1); });
    v.addEventListener('pause', function () { if (!v.ended) state(2); });
    v.addEventListener('waiting', function () { state(3); });
    v.addEventListener('ended', function () { info(); state(0); });
    v.addEventListener('timeupdate', info);
  }
})();
</script>
</body></html>`))

func (s *YouTubeServer) serveEmbed(w http.ResponseWriter, r *http.Request, id string, controls bool) {
	q := r.URL.Query()
	s.mu.Lock()
	v := s.st.Videos[id]
	code := s.playableLocked(v)
	title := "YouTube"
	if code == 0 {
		title = v.Title
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = ytEmbedPage.Execute(w, map[string]any{
		"Title": title, "Error": code, "Media": "/media/" + url.PathEscape(id), "Origin": q.Get("origin"),
		"Autoplay": q.Get("autoplay") == "1", "Controls": controls || q.Get("controls") != "0",
	})
}

// EmbedHandler serves the IFrame Player API, the embed and watch pages and their media.
func (s *YouTubeServer) EmbedHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /iframe_api", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = fmt.Fprintf(w, ytIframeAPI, s.EmbedURL)
	})
	mux.HandleFunc("GET /embed/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbed(w, r, r.PathValue("id"), false)
	})
	mux.HandleFunc("GET /watch", func(w http.ResponseWriter, r *http.Request) {
		s.serveEmbed(w, r, r.URL.Query().Get("v"), true)
	})
	mux.HandleFunc("GET /media/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		s.mu.Lock()
		v := s.st.Videos[id]
		code := s.playableLocked(v)
		s.mu.Unlock()
		if code != 0 {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(s.videoPath(id))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Content-Type", v.MimeType)
		http.ServeContent(w, r, "", v.CompletedAt, f)
	})
	return mux
}

// ---- Control (validations) ----

// ControlHandler serves /__emu/youtube/: inspection and validation controls.
func (s *YouTubeServer) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ytControlPath+"accounts", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := []map[string]any{}
		emails := make([]string, 0, len(s.accounts))
		for e := range s.accounts {
			emails = append(emails, e)
		}
		sort.Strings(emails)
		for _, e := range emails {
			out = append(out, map[string]any{"email": e, "channelId": s.channelOf(e)})
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"accounts": out})
	})
	mux.HandleFunc("GET "+ytControlPath+"channels/{channel}", func(w http.ResponseWriter, r *http.Request) {
		ch := r.PathValue("channel")
		s.mu.Lock()
		defer s.mu.Unlock()
		videos := []map[string]any{}
		for _, v := range s.st.Videos {
			if v.Channel != ch {
				continue
			}
			upload, processing, failure := s.processingLocked(v)
			videos = append(videos, map[string]any{
				"id": v.ID, "title": v.Title, "privacyStatus": v.Privacy, "embeddable": v.Embeddable,
				"uploadStatus": upload, "processingStatus": processing, "failureReason": failure, "size": v.Size,
			})
		}
		sort.Slice(videos, func(i, j int) bool { return videos[i]["id"].(string) < videos[j]["id"].(string) })
		playlists := []map[string]any{}
		for _, p := range s.sortedPlaylistsLocked() {
			if p.Channel != ch {
				continue
			}
			ids := []string{}
			for _, it := range p.Items {
				ids = append(ids, it.VideoID)
			}
			playlists = append(playlists, map[string]any{"id": p.ID, "title": p.Title, "privacyStatus": p.Privacy, "videoIds": ids})
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"channelId": ch, "videos": videos, "playlists": playlists})
	})
	mux.HandleFunc("GET "+ytControlPath+"uploads", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		out := []map[string]any{}
		for _, u := range s.st.Uploads {
			out = append(out, map[string]any{"id": u.ID, "channelId": u.Channel, "project": u.Project, "total": u.Total, "received": u.Received, "videoId": u.VideoID})
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"uploads": out})
	})
	mux.HandleFunc("POST "+ytControlPath+"videos/{id}/fail-processing", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		v := s.st.Videos[r.PathValue("id")]
		if v == nil {
			http.Error(w, "video not found", http.StatusNotFound)
			return
		}
		v.FailProcessing = true
		if err := s.persistLocked(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"id": v.ID, "failProcessing": true})
	})
	mux.HandleFunc("POST "+ytControlPath+"projects/{name}/quota/reset", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.projects[name]; !ok {
			http.Error(w, "project not declared", http.StatusNotFound)
			return
		}
		delete(s.st.Quota, name)
		if err := s.persistLocked(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"project": name, "reset": true})
	})
	mux.HandleFunc("GET "+ytControlPath+"projects/{name}/quota", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		s.mu.Lock()
		defer s.mu.Unlock()
		p, ok := s.projects[name]
		if !ok {
			http.Error(w, "project not declared", http.StatusNotFound)
			return
		}
		q := s.quotaLocked(name)
		writeJSONResp(w, http.StatusOK, map[string]any{"project": name, "day": q.Day, "uploads": q.Uploads, "dailyUploads": p.DailyUploads, "units": q.Units, "dailyUnits": p.DailyUnits})
	})
	// An account removing the project's access in its Google Account, as a person can.
	mux.HandleFunc("POST "+ytControlPath+"accounts/{email}/projects/{name}/revoke", func(w http.ResponseWriter, r *http.Request) {
		email, name := strings.ToLower(r.PathValue("email")), r.PathValue("name")
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.accounts[email]; !ok {
			http.Error(w, "account not declared", http.StatusNotFound)
			return
		}
		s.revokeLocked(name, email)
		if err := s.persistLocked(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"email": email, "project": name, "revoked": true})
	})
	return mux
}
