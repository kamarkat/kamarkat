package emulator

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ytHarness runs the stand-in over httptest servers. restart() starts a new
// server from the same state directory, as `kakt emu` restarting does.
type ytHarness struct {
	t     *testing.T
	dir   string
	cfg   Config
	now   time.Time
	srv   *YouTubeServer
	api   *httptest.Server
	embed *httptest.Server
	ctl   *httptest.Server
}

func newYTHarness(t *testing.T) *ytHarness {
	t.Helper()
	cfg := DefaultConfig()
	cfg.Capabilities.YouTube = true
	cfg.YouTube = YouTubeConfig{
		Projects: []YouTubeProjectConfig{{Name: "primary", DailyUploads: 5}, {Name: "other", DailyUploads: 5}},
		Accounts: []YouTubeAccountConfig{
			{Email: "maya@example.com", ChannelTitle: "Maya"},
			{Email: "sam@example.com", ChannelTitle: "Sam"},
			{Email: "nochannel@example.com", NoChannel: true},
		},
		ProcessingSeconds: 5,
	}
	if err := validateYouTubeConfig(cfg); err != nil {
		t.Fatal(err)
	}
	h := &ytHarness{t: t, dir: t.TempDir(), cfg: cfg, now: time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)}
	h.start()
	t.Cleanup(h.stop)
	return h
}

func (h *ytHarness) start() {
	h.t.Helper()
	srv, err := StartYouTubeServer(h.cfg, h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	srv.now = func() time.Time { return h.now }
	h.srv = srv
	h.api = httptest.NewServer(srv.APIHandler())
	h.embed = httptest.NewServer(srv.EmbedHandler())
	h.ctl = httptest.NewServer(srv.ControlHandler())
	srv.APIURL, srv.EmbedURL = h.api.URL, h.embed.URL
	if err := srv.PublishClientFiles(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ytHarness) stop() {
	h.api.Close()
	h.embed.Close()
	h.ctl.Close()
}

func (h *ytHarness) restart() {
	h.stop()
	h.start()
}

type ytClientFile struct {
	Installed struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	} `json:"installed"`
}

func (h *ytHarness) client(project string) ytClientFile {
	h.t.Helper()
	raw, err := os.ReadFile(h.srv.ClientFiles()[project])
	if err != nil {
		h.t.Fatal(err)
	}
	var c ytClientFile
	if err := json.Unmarshal(raw, &c); err != nil {
		h.t.Fatal(err)
	}
	return c
}

type ytTokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Scope   string `json:"scope"`
}

// signIn runs the OAuth flow as a browser and a desktop client do: the consent
// page, the account's approval, and the code exchange with PKCE.
func (h *ytHarness) signIn(project, account string, scopes ...string) ytTokens {
	h.t.Helper()
	c := h.client(project)
	verifier := "verifier-" + strings.Repeat("v", 40)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	redirect := "http://127.0.0.1:9/callback"
	q := url.Values{
		"client_id": {c.Installed.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"scope": {strings.Join(scopes, " ")}, "state": {"s1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"},
	}
	resp, err := http.Get(h.api.URL + "/o/oauth2/v2/auth?" + q.Encode())
	if err != nil {
		h.t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(page), account) {
		h.t.Fatalf("consent page %d does not offer %s", resp.StatusCode, account)
	}
	form := url.Values{"client_id": {c.Installed.ClientID}, "redirect_uri": {redirect}, "scope": {strings.Join(scopes, " ")},
		"state": {"s1"}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "decision": {"allow"}, "account": {account}}
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err = noRedirect.PostForm(h.api.URL+"/o/oauth2/v2/auth", form)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("code") == "" || loc.Query().Get("state") != "s1" {
		h.t.Fatalf("approval redirected to %q", resp.Header.Get("Location"))
	}
	resp, err = http.PostForm(h.api.URL+"/token", url.Values{
		"client_id": {c.Installed.ClientID}, "client_secret": {c.Installed.ClientSecret}, "grant_type": {"authorization_code"},
		"code": {loc.Query().Get("code")}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var tok ytTokens
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&tok) != nil || tok.Access == "" || tok.Refresh == "" {
		h.t.Fatalf("code exchange returned %d", resp.StatusCode)
	}
	return tok
}

func (h *ytHarness) refresh(project, refresh string) int {
	c := h.client(project)
	resp, err := http.PostForm(h.api.URL+"/token", url.Values{"client_id": {c.Installed.ClientID}, "client_secret": {c.Installed.ClientSecret},
		"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (h *ytHarness) call(method, path, token string, body any, hdr map[string]string) (int, http.Header, map[string]any) {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	target := path
	if strings.HasPrefix(path, "/") {
		target = h.api.URL + path
	}
	req, _ := http.NewRequest(method, target, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, resp.Header, out
}

func ytReason(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	errs, _ := e["errors"].([]any)
	if len(errs) == 0 {
		return ""
	}
	first, _ := errs[0].(map[string]any)
	r, _ := first["reason"].(string)
	return r
}

// webmBytes is a video file's first bytes (an EBML header) and padding.
func webmBytes(n int) []byte {
	b := bytes.Repeat([]byte{0x42}, n)
	copy(b, []byte{0x1A, 0x45, 0xDF, 0xA3})
	return b
}

func (h *ytHarness) startUpload(token string, size int, privacy string) (int, string) {
	h.t.Helper()
	code, hdr, _ := h.call(http.MethodPost, ytUploadPath+"?uploadType=resumable&part=snippet,status", token,
		map[string]any{"snippet": map[string]any{"title": "Leave a note"}, "status": map[string]any{"privacyStatus": privacy, "embeddable": true}},
		map[string]string{"X-Upload-Content-Length": fmt.Sprint(size), "X-Upload-Content-Type": "video/webm", "Content-Type": "application/json"})
	return code, hdr.Get("Location")
}

func (h *ytHarness) putChunk(token, uri string, data []byte, start, total int) (int, http.Header, map[string]any) {
	return h.call(http.MethodPut, uri, token, data, map[string]string{
		"Content-Range": fmt.Sprintf("bytes %d-%d/%d", start, start+len(data)-1, total),
	})
}

func (h *ytHarness) upload(token string, data []byte, privacy string) string {
	h.t.Helper()
	code, uri := h.startUpload(token, len(data), privacy)
	if code != http.StatusOK || uri == "" {
		h.t.Fatalf("starting the upload: %d", code)
	}
	half := len(data) / 2
	if c, hdr, _ := h.putChunk(token, uri, data[:half], 0, len(data)); c != http.StatusPermanentRedirect || hdr.Get("Range") != fmt.Sprintf("bytes=0-%d", half-1) {
		h.t.Fatalf("first part: %d %q", c, hdr.Get("Range"))
	}
	c, _, video := h.putChunk(token, uri, data[half:], half, len(data))
	if c != http.StatusOK || video["id"] == "" {
		h.t.Fatalf("last part: %d", c)
	}
	return video["id"].(string)
}

func (h *ytHarness) channel(email string) map[string]any {
	h.t.Helper()
	resp, err := http.Get(h.ctl.URL + ytControlPath + "accounts")
	if err != nil {
		h.t.Fatal(err)
	}
	var accts struct {
		Accounts []struct {
			Email     string `json:"email"`
			ChannelID string `json:"channelId"`
		} `json:"accounts"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&accts)
	resp.Body.Close()
	for _, a := range accts.Accounts {
		if a.Email == email {
			resp, err := http.Get(h.ctl.URL + ytControlPath + "channels/" + a.ChannelID)
			if err != nil {
				h.t.Fatal(err)
			}
			out := map[string]any{}
			_ = json.NewDecoder(resp.Body).Decode(&out)
			resp.Body.Close()
			return out
		}
	}
	h.t.Fatalf("no account %s", email)
	return nil
}

func ytVideoCount(ch map[string]any) int {
	v, _ := ch["videos"].([]any)
	return len(v)
}

func TestYouTubeUploadInPartsListsOneVideo(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	id := h.upload(tok.Access, webmBytes(4000), "unlisted")
	_, _, list := h.call(http.MethodGet, "/youtube/v3/videos?part=snippet,status&id="+id, tok.Access, nil, nil)
	items := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("listed %d videos", len(items))
	}
	v := items[0].(map[string]any)
	if v["snippet"].(map[string]any)["title"] != "Leave a note" || v["status"].(map[string]any)["privacyStatus"] != "unlisted" {
		t.Fatalf("video %v", v)
	}
	if n := ytVideoCount(h.channel("maya@example.com")); n != 1 {
		t.Fatalf("channel holds %d videos", n)
	}
}

func TestYouTubeInterruptedUploadResumesToOneVideo(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	data := webmBytes(3000)
	_, uri := h.startUpload(tok.Access, len(data), "unlisted")
	h.putChunk(tok.Access, uri, data[:1000], 0, len(data))
	h.putChunk(tok.Access, uri, data[1000:], 1000, len(data)) // the answer is lost
	code, _, video := h.call(http.MethodPut, uri, tok.Access, nil, map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", len(data))})
	if code != http.StatusOK || video["id"] == nil {
		t.Fatalf("asking the session: %d", code)
	}
	// Sending the last part again resolves to the same video.
	_, _, again := h.putChunk(tok.Access, uri, data[1000:], 1000, len(data))
	if again["id"] != video["id"] {
		t.Fatalf("same session gave %v then %v", video["id"], again["id"])
	}
	if n := ytVideoCount(h.channel("maya@example.com")); n != 1 {
		t.Fatalf("channel holds %d videos", n)
	}
}

func TestYouTubeRestartDuringUploadKeepsTheSession(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	data := webmBytes(3000)
	_, uri := h.startUpload(tok.Access, len(data), "unlisted")
	h.putChunk(tok.Access, uri, data[:1200], 0, len(data))
	h.restart()
	uri = strings.Replace(uri, uri[:strings.Index(uri, ytUploadPath)], h.api.URL, 1)
	code, hdr, _ := h.call(http.MethodPut, uri, tok.Access, nil, map[string]string{"Content-Range": fmt.Sprintf("bytes */%d", len(data))})
	if code != http.StatusPermanentRedirect || hdr.Get("Range") != "bytes=0-1199" {
		t.Fatalf("after restart the session reports %d %q", code, hdr.Get("Range"))
	}
	if c, _, v := h.putChunk(tok.Access, uri, data[1200:], 1200, len(data)); c != http.StatusOK || v["id"] == nil {
		t.Fatalf("finishing after restart: %d", c)
	}
	if n := ytVideoCount(h.channel("maya@example.com")); n != 1 {
		t.Fatalf("channel holds %d videos", n)
	}
}

func TestYouTubeInvalidOrIncompleteUploadNeverProcesses(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	// Incomplete: no video at all.
	_, uri := h.startUpload(tok.Access, 2000, "unlisted")
	h.putChunk(tok.Access, uri, webmBytes(800), 0, 2000)
	if n := ytVideoCount(h.channel("maya@example.com")); n != 0 {
		t.Fatalf("an incomplete upload became %d videos", n)
	}
	// Invalid file: a video that fails, never processed.
	id := h.upload(tok.Access, bytes.Repeat([]byte("not a video "), 200), "unlisted")
	h.now = h.now.Add(time.Minute)
	_, _, list := h.call(http.MethodGet, "/youtube/v3/videos?part=status,processingDetails&id="+id, tok.Access, nil, nil)
	v := list["items"].([]any)[0].(map[string]any)
	if v["status"].(map[string]any)["uploadStatus"] != "failed" || v["processingDetails"].(map[string]any)["processingStatus"] != "failed" {
		t.Fatalf("invalid file: %v", v)
	}
}

func TestYouTubeProcessingIsAsynchronousAndCanFail(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	ok := h.upload(tok.Access, webmBytes(2000), "unlisted")
	bad := h.upload(tok.Access, webmBytes(2000), "unlisted")
	status := func(id string) string {
		_, _, list := h.call(http.MethodGet, "/youtube/v3/videos?part=processingDetails&id="+id, tok.Access, nil, nil)
		return list["items"].([]any)[0].(map[string]any)["processingDetails"].(map[string]any)["processingStatus"].(string)
	}
	if status(ok) != "processing" {
		t.Fatalf("a new video reports %s", status(ok))
	}
	resp, _ := http.Post(h.ctl.URL+ytControlPath+"videos/"+bad+"/fail-processing", "", nil)
	resp.Body.Close()
	h.now = h.now.Add(6 * time.Second)
	if status(ok) != "succeeded" || status(bad) != "failed" {
		t.Fatalf("after processing: %s, %s", status(ok), status(bad))
	}
}

func TestYouTubeAccountIsolation(t *testing.T) {
	h := newYTHarness(t)
	maya := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	sam := h.signIn("primary", "sam@example.com", ytScopeForceSSL)
	private := h.upload(maya.Access, webmBytes(2000), "private")
	_, _, list := h.call(http.MethodGet, "/youtube/v3/videos?part=status&id="+private, sam.Access, nil, nil)
	if n := len(list["items"].([]any)); n != 0 {
		t.Fatalf("another account sees a private video")
	}
	_, _, pl := h.call(http.MethodPost, "/youtube/v3/playlists?part=snippet,status", maya.Access, map[string]any{"snippet": map[string]any{"title": "Notes"}}, nil)
	code, _, _ := h.call(http.MethodPost, "/youtube/v3/playlistItems?part=snippet", sam.Access, map[string]any{"snippet": map[string]any{
		"playlistId": pl["id"], "resourceId": map[string]any{"kind": "youtube#video", "videoId": private}}}, nil)
	if code != http.StatusNotFound {
		t.Fatalf("another account changed a private playlist: %d", code)
	}
	_, uri := h.startUpload(maya.Access, 2000, "unlisted")
	if c, _, _ := h.putChunk(sam.Access, uri, webmBytes(2000), 0, 2000); c != http.StatusNotFound {
		t.Fatalf("another account continued an upload: %d", c)
	}
}

func TestYouTubeScopesAndPlaylists(t *testing.T) {
	h := newYTHarness(t)
	uploadOnly := h.signIn("primary", "maya@example.com", ytScopeUpload)
	full := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	sam := h.signIn("primary", "sam@example.com", ytScopeForceSSL)
	id := h.upload(uploadOnly.Access, webmBytes(2000), "unlisted")
	code, _, body := h.call(http.MethodPost, "/youtube/v3/playlists?part=snippet,status", uploadOnly.Access, map[string]any{"snippet": map[string]any{"title": "Notes"}}, nil)
	if code != http.StatusForbidden || ytReason(body) != "insufficientPermissions" {
		t.Fatalf("youtube.upload created a playlist: %d %s", code, ytReason(body))
	}
	_, _, pl := h.call(http.MethodPost, "/youtube/v3/playlists?part=snippet,status", full.Access, map[string]any{"snippet": map[string]any{"title": "Notes"}}, nil)
	if pl["status"].(map[string]any)["privacyStatus"] != "private" {
		t.Fatalf("a new playlist is %v", pl["status"])
	}
	item := map[string]any{"snippet": map[string]any{"playlistId": pl["id"], "resourceId": map[string]any{"kind": "youtube#video", "videoId": id}}}
	if code, _, body := h.call(http.MethodPost, "/youtube/v3/playlistItems?part=snippet", uploadOnly.Access, item, nil); code != http.StatusForbidden || ytReason(body) != "insufficientPermissions" {
		t.Fatalf("youtube.upload inserted an item: %d", code)
	}
	if code, _, _ := h.call(http.MethodPost, "/youtube/v3/playlistItems?part=snippet", full.Access, item, nil); code != http.StatusOK {
		t.Fatalf("youtube.force-ssl could not insert: %d", code)
	}
	// Another channel's private video is not found, as YouTube answers.
	samPrivate := h.upload(sam.Access, webmBytes(2000), "private")
	other := map[string]any{"snippet": map[string]any{"playlistId": pl["id"], "resourceId": map[string]any{"kind": "youtube#video", "videoId": samPrivate}}}
	if code, _, body := h.call(http.MethodPost, "/youtube/v3/playlistItems?part=snippet", full.Access, other, nil); code != http.StatusNotFound || ytReason(body) != "videoNotFound" {
		t.Fatalf("a playlist took another channel's private video: %d", code)
	}
}

func TestYouTubeEmbeddedPlayback(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	unlisted := h.upload(tok.Access, webmBytes(2000), "unlisted")
	private := h.upload(tok.Access, webmBytes(2000), "private")
	h.now = h.now.Add(10 * time.Second)
	get := func(path string) (int, string) {
		resp, err := http.Get(h.embed.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if _, js := get("/iframe_api"); !strings.Contains(js, h.embed.URL) || !strings.Contains(js, "onYouTubeIframeAPIReady") || !strings.Contains(js, "PlayerState") {
		t.Fatalf("iframe_api does not define the player contract")
	}
	if _, page := get("/embed/" + unlisted); !strings.Contains(page, `<video id="v"`) || !strings.Contains(page, "onStateChange") {
		t.Fatalf("an unlisted video's embed does not play")
	}
	if code, _ := get("/media/" + unlisted); code != http.StatusOK {
		t.Fatalf("an unlisted video's media: %d", code)
	}
	if _, page := get("/embed/" + private); !strings.Contains(page, `data-error="100"`) {
		t.Fatalf("a private video's embed is not unavailable")
	}
	if code, _ := get("/media/" + private); code != http.StatusNotFound {
		t.Fatalf("a private video's media: %d", code)
	}
	if _, page := get("/embed/missing0000"); !strings.Contains(page, "Video unavailable") {
		t.Fatalf("a missing video's embed is not unavailable")
	}
}

func TestYouTubeNoChannelIsRefusedUpload(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "nochannel@example.com", ytScopeForceSSL)
	_, _, ch := h.call(http.MethodGet, "/youtube/v3/channels?part=snippet&mine=true", tok.Access, nil, nil)
	if n := len(ch["items"].([]any)); n != 0 {
		t.Fatalf("an account with no channel lists %d", n)
	}
	code, _, body := h.call(http.MethodPost, ytUploadPath+"?uploadType=resumable&part=snippet,status", tok.Access,
		map[string]any{"snippet": map[string]any{"title": "x"}}, map[string]string{"X-Upload-Content-Length": "10"})
	if code != http.StatusUnauthorized || ytReason(body) != "youtubeSignupRequired" {
		t.Fatalf("upload without a channel: %d %s", code, ytReason(body))
	}
}

func TestYouTubeQuotaIsPerProject(t *testing.T) {
	h := newYTHarness(t)
	wp := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	other := h.signIn("other", "maya@example.com", ytScopeForceSSL)
	for i := 0; i < 5; i++ {
		if code, _ := h.startUpload(wp.Access, 100, "unlisted"); code != http.StatusOK {
			t.Fatalf("upload %d refused: %d", i, code)
		}
	}
	code, hdr := h.startUpload(wp.Access, 100, "unlisted")
	_ = hdr
	if code != http.StatusForbidden {
		t.Fatalf("past the allowance: %d", code)
	}
	if code, _ := h.startUpload(other.Access, 100, "unlisted"); code != http.StatusOK {
		t.Fatalf("another project was refused: %d", code)
	}
	resp, _ := http.Post(h.ctl.URL+ytControlPath+"projects/primary/quota/reset", "", nil)
	resp.Body.Close()
	if code, _ := h.startUpload(wp.Access, 100, "unlisted"); code != http.StatusOK {
		t.Fatalf("after reset: %d", code)
	}
}

func TestYouTubeRevocationRejectsAccessAndRefresh(t *testing.T) {
	h := newYTHarness(t)
	a := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	b := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	resp, err := http.PostForm(h.api.URL+"/revoke", url.Values{"token": {a.Access}})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %v %d", err, resp.StatusCode)
	}
	resp.Body.Close()
	for _, tok := range []string{a.Access, b.Access} {
		if code, _, _ := h.call(http.MethodGet, "/youtube/v3/channels?part=id&mine=true", tok, nil, nil); code != http.StatusUnauthorized {
			t.Fatalf("a revoked access token works: %d", code)
		}
	}
	for _, r := range []string{a.Refresh, b.Refresh} {
		if code := h.refresh("primary", r); code != http.StatusBadRequest {
			t.Fatalf("a revoked refresh token works: %d", code)
		}
	}
	// A person removing access in their Google Account does the same.
	c := h.signIn("primary", "sam@example.com", ytScopeForceSSL)
	resp, _ = http.Post(h.ctl.URL+ytControlPath+"accounts/sam@example.com/projects/primary/revoke", "", nil)
	resp.Body.Close()
	if code := h.refresh("primary", c.Refresh); code != http.StatusBadRequest {
		t.Fatalf("refresh after account revocation: %d", code)
	}
}

func TestYouTubeStateSurvivesRestart(t *testing.T) {
	h := newYTHarness(t)
	tok := h.signIn("primary", "maya@example.com", ytScopeForceSSL)
	id := h.upload(tok.Access, webmBytes(2000), "unlisted")
	_, _, pl := h.call(http.MethodPost, "/youtube/v3/playlists?part=snippet,status", tok.Access, map[string]any{"snippet": map[string]any{"title": "Notes"}}, nil)
	h.call(http.MethodPost, "/youtube/v3/playlistItems?part=snippet", tok.Access, map[string]any{"snippet": map[string]any{
		"playlistId": pl["id"], "resourceId": map[string]any{"kind": "youtube#video", "videoId": id}}}, nil)
	_, pending := h.startUpload(tok.Access, 500, "unlisted")
	clientBefore := h.client("primary").Installed.ClientID
	h.restart()
	if h.client("primary").Installed.ClientID != clientBefore {
		t.Fatalf("the OAuth client changed across a restart")
	}
	if code, _, _ := h.call(http.MethodGet, "/youtube/v3/channels?part=id&mine=true", tok.Access, nil, nil); code != http.StatusOK {
		t.Fatalf("the grant did not survive: %d", code)
	}
	ch := h.channel("maya@example.com")
	pls := ch["playlists"].([]any)
	if ytVideoCount(ch) != 1 || len(pls) != 1 || len(pls[0].(map[string]any)["videoIds"].([]any)) != 1 {
		t.Fatalf("after restart: %v", ch)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "youtube", "videos", id)); err != nil {
		t.Fatalf("the video's bytes did not survive: %v", err)
	}
	pending = strings.Replace(pending, pending[:strings.Index(pending, ytUploadPath)], h.api.URL, 1)
	if code, _, _ := h.call(http.MethodPut, pending, tok.Access, nil, map[string]string{"Content-Range": "bytes */500"}); code != http.StatusPermanentRedirect {
		t.Fatalf("the unfinished session did not survive: %d", code)
	}
}
