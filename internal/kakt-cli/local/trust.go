package local

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/binaries"
)

// PFAnchor is the dedicated macOS pf sub-anchor under Apple's pre-wired
// `com.apple/*` anchor, so loading or flushing local ingress redirects never
// disturbs the system pf ruleset.
const PFAnchor = "com.apple/kamarkat-local"

// TrustCA installs the instance's mkcert root CA into the host OS and browser
// trust stores (`CAROOT=<instanceDir>/ca mkcert -install`). This is intentionally
// interactive and may prompt for sudo/Keychain authorization.
func TrustCA(ctx context.Context, instanceName string) error {
	st, instanceDir, err := loadExistingState(instanceName)
	if err != nil {
		return err
	}
	caDir := filepath.Join(instanceDir, "ca")
	rootCA := filepath.Join(caDir, "rootCA.pem")
	if !fileExists(rootCA) {
		return fmt.Errorf("instance %q has no mkcert CA at %s yet; run `kakt local up --name %s` first",
			st.Name, rootCA, st.Name)
	}

	mm, err := binaries.NewMkcertManager()
	if err != nil {
		return err
	}
	if err := mm.EnsureInstalled(ctx); err != nil {
		return err
	}

	fmt.Printf("[local] Installing mkcert CA for %q (%s) into host trust store...\n", st.Name, rootCA)
	cmd := exec.CommandContext(ctx, mm.GetPath(), "-install")
	cmd.Env = append(os.Environ(), "CAROOT="+caDir)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mkcert -install: %w", err)
	}
	fmt.Printf("[local] ✓ Host trust store updated for %q\n", st.Name)
	return nil
}

// TrustPorts forwards 127.0.0.1:80 and 127.0.0.1:443 to the instance's unprivileged
// ingress ports (e.g. 18080/18443) via macOS pf when standard ports were not bound.
func TrustPorts(ctx context.Context, instanceName string) error {
	st, _, err := loadExistingState(instanceName)
	if err != nil {
		return err
	}
	if !needsPortForward(st.Ports) {
		fmt.Printf("[local] Instance %q already binds standard ingress ports (80/443)\n", st.Name)
		return nil
	}
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("automatic port forwarding is supported on macOS only; instance %q ingress is on http=127.0.0.1:%d https=127.0.0.1:%d",
			st.Name, st.Ports.HTTP, st.Ports.HTTPS)
	}

	rules := RenderPFRules(st.Ports.HTTP, st.Ports.HTTPS)
	fmt.Printf("[local] Configuring macOS pf loopback redirect (80->%d, 443->%d) under anchor %s (sudo required)...\n",
		st.Ports.HTTP, st.Ports.HTTPS, PFAnchor)
	load := exec.CommandContext(ctx, "sudo", "pfctl", "-a", PFAnchor, "-f", "-")
	load.Stdin = strings.NewReader(rules)
	load.Stdout = os.Stdout
	load.Stderr = os.Stderr
	if err := load.Run(); err != nil {
		return fmt.Errorf("load pf anchor %s: %w", PFAnchor, err)
	}

	enable := exec.CommandContext(ctx, "sudo", "pfctl", "-E")
	enable.Stdin = os.Stdin
	enable.Stdout = os.Stdout
	enable.Stderr = os.Stderr
	if err := enable.Run(); err != nil {
		return fmt.Errorf("enable pf: %w", err)
	}
	fmt.Printf("[local] ✓ Loopback :80/:443 forwarded to :%d/:%d for %q (remove with `kakt local trust ports --remove`)\n",
		st.Ports.HTTP, st.Ports.HTTPS, st.Name)
	return nil
}

// UntrustPorts flushes the Kamarkat pf anchor on macOS.
func UntrustPorts(ctx context.Context) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("pf port-forward removal is supported on macOS only")
	}
	fmt.Printf("[local] Flushing macOS pf anchor %s (sudo required)...\n", PFAnchor)
	cmd := exec.CommandContext(ctx, "sudo", "pfctl", "-a", PFAnchor, "-F", "all")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("flush pf anchor %s: %w", PFAnchor, err)
	}
	fmt.Printf("[local] ✓ Removed loopback redirects in %s\n", PFAnchor)
	return nil
}

// RenderPFRules builds macOS pf rdr rules mapping standard 80/443 on lo0 to
// unprivileged local ingress ports, omitting any port already equal to its standard port.
func RenderPFRules(httpPort, httpsPort int) string {
	var b strings.Builder
	if httpPort > 0 && httpPort != 80 {
		fmt.Fprintf(&b, "rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 80 -> 127.0.0.1 port %d\n", httpPort)
	}
	if httpsPort > 0 && httpsPort != 443 {
		fmt.Fprintf(&b, "rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 443 -> 127.0.0.1 port %d\n", httpsPort)
	}
	return b.String()
}

func needsPortForward(p InstancePorts) bool {
	return (p.HTTP > 0 && p.HTTP != 80) || (p.HTTPS > 0 && p.HTTPS != 443)
}

func loadExistingState(instanceName string) (*InstanceState, string, error) {
	if err := ValidateInstanceName(instanceName); err != nil {
		return nil, "", err
	}
	dir, err := InstanceDir(instanceName)
	if err != nil {
		return nil, "", err
	}
	st, err := LoadState(dir)
	if err != nil {
		return nil, "", err
	}
	if st == nil {
		return nil, "", fmt.Errorf("local instance %q does not exist; start it with:\n  kakt local up --name %s",
			instanceName, instanceName)
	}
	return st, dir, nil
}
