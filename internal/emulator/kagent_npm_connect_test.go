package emulator

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// connectThrough opens a CONNECT tunnel to target through proxyAddr, as Node's fetch (and so corepack) does even for a
// plain-HTTP registry, and returns the proxy's status and, when tunnelled, the tunnel.
func connectThrough(t *testing.T, proxyAddr, target string) (int, net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	return resp.StatusCode, conn, br
}

// An Actor reaches the emulator's npm registry, which it is given as npm_config_registry, through a CONNECT tunnel
// with no policy rule, as on the forward path; any other local port with no rule is still refused.
func TestActorConnectTunnelsToEmulatorNPMRegistry(t *testing.T) {
	reg, err := newNPMRegistryWithUpstream(t.TempDir(), "http://127.0.0.1:1", nil)
	if err != nil {
		t.Fatalf("newNPMRegistryWithUpstream: %v", err)
	}
	regSrv := httptest.NewServer(reg.Handler())
	t.Cleanup(regSrv.Close)
	reg.SetEndpoint(regSrv.URL)

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(other.Close)

	b := &ateapiBridge{sup: &KagentSupervisor{npmRegistry: reg, dir: t.TempDir()}}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.handleActorConnectMITM(w, r, "default", "actor-1", "uid-1", &http.Transport{})
	}))
	t.Cleanup(proxy.Close)
	proxyAddr := strings.TrimPrefix(proxy.URL, "http://")

	regHost := strings.TrimPrefix(regSrv.URL, "http://")
	status, conn, br := connectThrough(t, proxyAddr, regHost)
	if status != http.StatusOK {
		t.Fatalf("CONNECT to the emulator's npm registry: status %d, want 200", status)
	}
	fmt.Fprintf(conn, "GET /-/ping HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", regHost)
	ping, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil || ping.StatusCode != http.StatusOK {
		t.Fatalf("registry ping through the tunnel: %v %v", ping, err)
	}

	otherURL, _ := url.Parse(other.URL)
	if status, _, _ := connectThrough(t, proxyAddr, otherURL.Host); status != http.StatusForbidden {
		t.Fatalf("CONNECT to a local port with no rule: status %d, want 403", status)
	}
}
