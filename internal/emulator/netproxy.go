package emulator

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ciliumPolicyListGVK = schema.GroupVersionKind{
	Group:   "cilium.io",
	Version: "v2",
	Kind:    "CiliumNetworkPolicyList",
}

// NetworkPolicyGuard enforces Kamarkat ADR-106 sandbox egress boundaries in
// userspace for Process Workload Runner child processes:
//   - denies SDK internal port 3000 (sandbox-deny-sdk-internal-port)
//   - denies RFC1918 and link-local cloud metadata (169.254.169.254)
//   - allows explicit platform endpoints (SDK sandbox port 3009, agent-vault, workspace-sync)
//   - evaluates CiliumNetworkPolicy toFQDNs rules in the pod's namespace
type NetworkPolicyGuard struct {
	Client         client.Reader
	Events         *EventLog
	AllowedAddrs   map[string]bool // explicit host:port local platform services allowed
	SidecarTargets map[int]string  // local pod sidecar ports (e.g. 7070/7071) redirected to emulator handlers
	ExtraFQDNs     []string
}

// PodProxy represents a dedicated HTTP/CONNECT proxy bound to 127.0.0.1:0 for one sandbox pod.
type PodProxy struct {
	Addr       string
	localPorts map[int]bool
	server     *http.Server
	ln         net.Listener
}

// Close shuts down the per-pod proxy listener.
func (p *PodProxy) Close() error {
	if p == nil || p.server == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return p.server.Shutdown(ctx)
}

// StartPodProxy binds an isolated proxy for namespace/podName. Optional localPorts
// list loopback ports allocated exclusively to this pod's own in-pod sidecars or
// child processes (e.g. PORT, COMPUTER_APP_PORT, APP_SERVER_PORT); traffic to
// any other loopback port remains blocked under ADR-106.
func (g *NetworkPolicyGuard) StartPodProxy(namespace, podName string, localPorts ...int) (*PodProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("binding pod egress proxy: %w", err)
	}
	allowedLocal := make(map[int]bool, len(localPorts))
	for _, p := range localPorts {
		if p > 0 && p != 3000 {
			allowedLocal[p] = true
		}
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHost, targetPort := extractHostPort(r)
		normHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(targetHost)), ".")
		if r.Method != http.MethodConnect && (normHost == "127.0.0.1" || normHost == "localhost") {
			if target, ok := g.SidecarTargets[targetPort]; ok && target != "" {
				forwardHTTPTo(w, r, target)
				return
			}
		}
		if (normHost == "127.0.0.1" || normHost == "localhost" || normHost == "::1") && targetPort != 3000 && allowedLocal[targetPort] {
			if r.Method == http.MethodConnect {
				tunnelConnect(w, net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))
				return
			}
			forwardHTTP(w, r)
			return
		}
		allowed, policy, reason := g.Evaluate(r.Context(), namespace, targetHost, targetPort)
		if !allowed {
			if g.Events != nil {
				g.Events.Record(EventRecord{
					Kind:      "network_denied",
					Namespace: namespace,
					Pod:       podName,
					Target:    net.JoinHostPort(targetHost, strconv.Itoa(targetPort)),
					Policy:    policy,
					Message:   reason,
				})
			}
			w.Header().Set("X-Kamarkat-Policy-Denied", policy)
			http.Error(w, fmt.Sprintf("egress blocked by %s: %s", policy, reason), http.StatusForbidden)
			return
		}
		if r.Method == http.MethodConnect {
			tunnelConnect(w, net.JoinHostPort(targetHost, strconv.Itoa(targetPort)))
			return
		}
		forwardHTTP(w, r)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return &PodProxy{Addr: "http://" + ln.Addr().String(), localPorts: allowedLocal, server: srv, ln: ln}, nil
}

// Evaluate checks whether a sandbox pod in namespace may connect to host:port.
func (g *NetworkPolicyGuard) Evaluate(ctx context.Context, namespace, host string, port int) (bool, string, string) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false, "adr-106-default-deny", "empty destination host"
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))

	// Explicit sandbox-deny-sdk-internal-port (ADR-106)
	if isLoopbackOrSDKHost(host) && port == 3000 {
		return false, "sandbox-deny-sdk-internal-port", "sandboxes may not reach internal SDK port 3000 (use port 3009)"
	}

	// Explicit platform services allowed (e.g., SDK :3009, agent-vault, workspace-sync, gateway)
	if g.AllowedAddrs[target] || (port == 3009 && isLoopbackOrSDKHost(host)) {
		return true, "sandbox-allow-platform", "platform endpoint allowed"
	}

	// Block RFC1918 & cloud metadata IPs unconditionally (ADR-106)
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return false, "adr-106-egress-deny-private", fmt.Sprintf("destination IP %s is in RFC1918/metadata/loopback space", ip.String())
		}
	}

	// Check CiliumNetworkPolicy toFQDNs rules in the pod's namespace
	fqdns := append([]string{}, g.ExtraFQDNs...)
	if g.Client != nil {
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(ciliumPolicyListGVK)
		if err := g.Client.List(ctx, &list, client.InNamespace(namespace)); err == nil {
			fqdns = append(fqdns, extractCiliumFQDNs(list.Items)...)
		}
	}
	for _, pat := range fqdns {
		if matchFQDN(pat, host) {
			return true, "cilium-to-fqdns", fmt.Sprintf("matched FQDN rule %q", pat)
		}
	}

	return false, "adr-106-default-deny", fmt.Sprintf("destination %s not permitted by CiliumNetworkPolicy", target)
}

func extractCiliumFQDNs(items []unstructured.Unstructured) []string {
	var out []string
	for _, item := range items {
		egress, found, _ := unstructured.NestedSlice(item.Object, "spec", "egress")
		if !found {
			continue
		}
		for _, rule := range egress {
			rm, ok := rule.(map[string]any)
			if !ok {
				continue
			}
			toFQDNs, ok := rm["toFQDNs"].([]any)
			if !ok {
				continue
			}
			for _, f := range toFQDNs {
				fm, ok := f.(map[string]any)
				if !ok {
					continue
				}
				if name, ok := fm["matchName"].(string); ok && name != "" {
					out = append(out, strings.ToLower(name))
				}
				if pat, ok := fm["matchPattern"].(string); ok && pat != "" {
					out = append(out, strings.ToLower(pat))
				}
			}
		}
	}
	return out
}

func matchFQDN(pattern, host string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "*" || pattern == host {
		return true
	}
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // ".example.com"
		return strings.HasSuffix(host, suffix) && len(host) > len(suffix)
	}
	return false
}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() || ip.IsUnspecified() {
		return true
	}
	return false
}

func extractHostPort(r *http.Request) (string, int) {
	raw := r.Host
	if r.URL != nil && r.URL.Host != "" {
		raw = r.URL.Host
	}
	host, portStr, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
		if r.Method == http.MethodConnect || (r.URL != nil && r.URL.Scheme == "https") {
			return host, 443
		}
		return host, 80
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return host, 80
	}
	return host, p
}

func tunnelConnect(w http.ResponseWriter, addr string) {
	dst, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = dst.Close()
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		_ = dst.Close()
		return
	}
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	var wg sync.WaitGroup
	wg.Add(2)
	pipe := func(a, b net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		_ = a.Close()
	}
	go pipe(dst, clientConn)
	go pipe(clientConn, dst)
	wg.Wait()
}

func forwardHTTP(w http.ResponseWriter, r *http.Request) {
	forwardHTTPTo(w, r, "")
}

func forwardHTTPTo(w http.ResponseWriter, r *http.Request, overrideHost string) {
	req := r.Clone(r.Context())
	req.RequestURI = ""
	if req.URL.Scheme == "" {
		req.URL.Scheme = "http"
	}
	if overrideHost != "" {
		req.URL.Host = overrideHost
		req.Host = overrideHost
	} else if req.URL.Host == "" {
		req.URL.Host = r.Host
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vals := range resp.Header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func isLoopbackOrSDKHost(host string) bool {
	return host == "127.0.0.1" || host == "localhost" || strings.HasSuffix(host, "-sdk") || strings.Contains(host, "-sdk.")
}
