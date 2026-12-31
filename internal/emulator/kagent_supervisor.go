package emulator

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"gopkg.in/yaml.v3"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// KagentSupervisor supervises pinned upstream `ate-idp-server`, `kagent-controller`,
// the host-process `substrate.ateapi.v1.Control` & `atenet-router` gRPC bridges,
// and per-Actor processes isolated by `actorShimCSource`.
type KagentSupervisor struct {
	ControllerURL     string
	ControlVirtualURL string
	IdPIssuerURL      string
	JWKSURL           string
	Namespace            string
	CallerTokenFile      string
	CallerUID            string
	AteAPIAddr           string
	RouterURL            string
	controllerKubeconfig string

	cfg             Config
	resolved        ResolvedKagentPaths
	pki             *LocalPKI
	s3              *S3Supervisor
	ociRegistry     *OCIRegistry
	npmRegistry     *NPMRegistry
	events          *EventLog
	clientset       kubernetes.Interface
	k8sClient       client.Client
	restCfg         *rest.Config
	kubeconfigPath  string
	stateDir        string
	dir             string
	imageMap          map[string]ImageTarget
	ctrlVirtualPort   int
	preferredPorts    KagentPortPrefs
	allocatedPorts    KagentPortPrefs

	runCtx    context.Context
	runCancel context.CancelFunc

	keyMu      sync.Mutex
	signingKey *ecdsa.PrivateKey
	signingKID string

	bridge      *ateapiBridge
	grpcServers []*grpc.Server
	httpServers []*http.Server
	procsMu     sync.Mutex
	procs       map[string]*supervisedProc
}

// StartKagent boots the full real kagent + substrate stack using cached artifacts.
// Offline only: run `kakt emu fetch kagent` before `up`.
func StartKagent(
	ctx context.Context,
	cfg Config,
	resolved ResolvedKagentPaths,
	pki *LocalPKI,
	pg *PostgresSupervisor,
	s3 *S3Supervisor,
	ociReg *OCIRegistry,
	npmReg *NPMRegistry,
	events *EventLog,
	clientset kubernetes.Interface,
	k8sClient client.Client,
	restCfg *rest.Config,
	kubeconfigPath string,
	stateDir string,
	preferredPorts KagentPortPrefs,
	usedPorts map[int]bool,
) (*KagentSupervisor, error) {
	if pg == nil || pg.AdminURL == "" {
		return nil, fmt.Errorf("capabilities.kagent requires supervised or configured PostgreSQL (run `kakt emu fetch postgres`)")
	}
	runCtx, cancel := context.WithCancel(ctx)
	dir := filepath.Join(stateDir, "kagent")
	secDir := filepath.Join(dir, "secrets")
	for _, d := range []string{dir, secDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			cancel()
			return nil, fmt.Errorf("creating kagent directories: %w", err)
		}
	}

	s := &KagentSupervisor{
		Namespace:      cfg.Namespace,
		cfg:            cfg,
		resolved:       resolved,
		pki:            pki,
		s3:             s3,
		ociRegistry:    ociReg,
		npmRegistry:    npmReg,
		events:         events,
		clientset:      clientset,
		k8sClient:      k8sClient,
		restCfg:        restCfg,
		kubeconfigPath: kubeconfigPath,
		stateDir:       stateDir,
		dir:            dir,
		imageMap:       cfg.ImageMap,
		preferredPorts: preferredPorts,
		runCtx:         runCtx,
		runCancel:      cancel,
		procs:          map[string]*supervisedProc{},
	}

	// 1. Load or generate persistent ES256 Actor JWT authority pool for ate-idp-server.
	poolPath := filepath.Join(secDir, "idp-pool.json")
	privKey, kid, err := loadOrCreateIDPPool(poolPath)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("preparing ate-idp-server JWT pool: %w", err)
	}
	s.signingKey = privKey
	s.signingKID = kid

	// credbundle.Parse requires PKCS#8 private key first, followed by certificate chain.
	idpBundlePath := filepath.Join(secDir, "idp-cred-bundle.pem")
	bundleBytes, err := buildPKCS8CredentialBundle(pki.ServerCertPEM, pki.ServerKeyPEM, pki.CACertPEM)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("building ate-idp-server credential bundle: %w", err)
	}
	if err := os.WriteFile(idpBundlePath, bundleBytes, 0o600); err != nil {
		cancel()
		return nil, err
	}

	// 2. Provision kagent PostgreSQL database & roles, plus Ed25519 push key & caller SA token.
	ownerURL, rwURL, ownerRole, rwRole, err := provisionKagentDatabase(runCtx, pg.AdminURL, cfg, secDir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("provisioning kagent database: %w", err)
	}
	ownerURLFile := filepath.Join(secDir, "db-owner-url")
	rwURLFile := filepath.Join(secDir, "db-readwrite-url")
	if err := os.WriteFile(ownerURLFile, []byte(ownerURL), 0o600); err != nil {
		cancel()
		return nil, err
	}
	if err := os.WriteFile(rwURLFile, []byte(rwURL), 0o600); err != nil {
		cancel()
		return nil, err
	}

	pushKeyPath := filepath.Join(secDir, "push-private-key.pem")
	if err := ensureEd25519PushKeyPEM(pushKeyPath); err != nil {
		cancel()
		return nil, fmt.Errorf("preparing push signing key: %w", err)
	}

	callerUID, err := ensureStableCallerUID(secDir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("preparing stable kagent caller UID: %w", err)
	}
	s.CallerUID = callerUID

	callerTokenFile, err := s.ensureCallerServiceAccountToken(runCtx, secDir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("minting kagent caller token: %w", err)
	}
	s.CallerTokenFile = callerTokenFile

	ctrlKubeconfig, err := s.startControllerKubeProxy(usedPorts)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("starting kagent controller kubeconfig proxy: %w", err)
	}
	s.controllerKubeconfig = ctrlKubeconfig

	if err := s.ensureDefaultWorkerPool(runCtx); err != nil {
		cancel()
		return nil, fmt.Errorf("seeding default WorkerPool: %w", err)
	}

	// 3. Allocate ports for ate-idp-server, kagent-controller, virtual controlProxy, ateapi, router.
	idpPort, err := FindAvailablePort(preferredPorts.IdP, usedPorts, os.Stderr)
	if err != nil {
		cancel()
		return nil, err
	}
	usedPorts[idpPort] = true
	s.allocatedPorts.IdP = idpPort
	s.IdPIssuerURL = fmt.Sprintf("https://127.0.0.1:%d", idpPort)
	s.JWKSURL = s.IdPIssuerURL + "/openid/v1/jwks"

	ctrlPort, err := FindAvailablePort(preferredPorts.Controller, usedPorts, os.Stderr)
	if err != nil {
		cancel()
		return nil, err
	}
	usedPorts[ctrlPort] = true
	s.allocatedPorts.Controller = ctrlPort
	s.ControllerURL = fmt.Sprintf("http://127.0.0.1:%d", ctrlPort)

	ctrlVirtualPort, err := FindAvailablePort(preferredPorts.ControlVirtual, usedPorts, os.Stderr)
	if err != nil {
		cancel()
		return nil, err
	}
	usedPorts[ctrlVirtualPort] = true
	s.ctrlVirtualPort = ctrlVirtualPort
	s.allocatedPorts.ControlVirtual = ctrlVirtualPort
	// The control plane has a hostname of its own, as kagent's chart gives it a Service name
	// (<release>-controller.<namespace>.svc): kagent treats every origin on the control plane's host as the
	// control plane, so it must not share `localhost` with the platform services Actors call.
	s.ControlVirtualURL = fmt.Sprintf("http://kagent-controller.localhost:%d", ctrlVirtualPort)

	// 4. Start bridge + ateapi.Control + atenet-router gRPC servers.
	s.bridge = newAteapiBridge(s)
	ateAddr, routerURL, err := s.StartAteServers(runCtx, usedPorts)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("starting ateapi/atenet servers: %w", err)
	}
	s.AteAPIAddr = ateAddr
	s.RouterURL = routerURL

	// Fallback proxy on ControlVirtualURL for non-shimmed clients calling runtime controlPlaneUrl.
	if err := s.startControlVirtualFallbackProxy(ctrlVirtualPort); err != nil {
		_ = s.Stop()
		return nil, err
	}

	// 5. Start supervised ate-idp-server.
	if err := s.startIdPServer(runCtx, idpPort, poolPath, idpBundlePath); err != nil {
		_ = s.Stop()
		return nil, err
	}

	// 6. Write kagent controller.yaml & start supervised kagent-controller.
	ctrlCfgPath := filepath.Join(dir, "controller.yaml")
	if err := s.writeControllerConfig(ctrlCfgPath, ctrlPort, ownerURLFile, ownerRole, rwURLFile, rwRole, pushKeyPath); err != nil {
		_ = s.Stop()
		return nil, err
	}
	if err := s.startController(runCtx, ctrlPort, ctrlCfgPath); err != nil {
		_ = s.Stop()
		return nil, err
	}

	return s, nil
}

func (s *KagentSupervisor) SetImageMap(m map[string]ImageTarget) {
	s.procsMu.Lock()
	defer s.procsMu.Unlock()
	s.imageMap = m
}

func (s *KagentSupervisor) Stop() error {
	if s == nil {
		return nil
	}
	if s.bridge != nil {
		s.bridge.stopAll()
	}
	if s.runCancel != nil {
		s.runCancel()
	}
	s.procsMu.Lock()
	for _, name := range []string{"kagent-controller", "ate-idp-server"} {
		if p := s.procs[name]; p != nil {
			p.stop()
			delete(s.procs, name)
		}
	}
	s.procsMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, hs := range s.httpServers {
		if hs != nil {
			_ = hs.Shutdown(ctx)
		}
	}
	for _, gs := range s.grpcServers {
		if gs != nil {
			gs.Stop()
		}
	}
	return nil
}

func (b *ateapiBridge) stopAll() {
	b.mu.Lock()
	var procs []*actorProcHandle
	for _, rec := range b.actors {
		if rec.Proc != nil {
			procs = append(procs, rec.Proc)
			rec.Proc = nil
		}
	}
	var sinks []*podLogSink
	for _, s := range b.actorLogs {
		if s != nil {
			sinks = append(sinks, s)
		}
	}
	b.mu.Unlock()
	for _, p := range procs {
		p.stop()
	}
	for _, s := range sinks {
		s.Close()
	}
}

// MintActorJWT signs a substrate Actor JWT with the active ES256 authority in idp-pool.json.
func (s *KagentSupervisor) MintActorJWT(atespace, actorName, actorUID string, audiences []string, expSeconds int64) (string, time.Time, error) {
	s.keyMu.Lock()
	key := s.signingKey
	kid := s.signingKID
	s.keyMu.Unlock()
	if key == nil {
		return "", time.Time{}, fmt.Errorf("actor JWT signing key not initialized")
	}
	if expSeconds <= 0 {
		expSeconds = 300
	}
	now := time.Now().UTC()
	exp := now.Add(time.Duration(expSeconds) * time.Second)

	type substrateClaims struct {
		Atespace  string `json:"atespace"`
		ActorName string `json:"actorName"`
		ActorUID  string `json:"actorUID"`
	}
	claims := struct {
		jwt.RegisteredClaims
		Actor substrateClaims `json:"actor.ate.dev"`
	}{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.IdPIssuerURL,
			Subject:   "actor/" + atespace + "/" + actorName,
			Audience:  jwt.ClaimStrings(audiences),
			ExpiresAt: jwt.NewNumericDate(exp),
			NotBefore: jwt.NewNumericDate(now),
			IssuedAt:  jwt.NewNumericDate(now),
			ID:        newUID(),
		},
		Actor: substrateClaims{
			Atespace:  atespace,
			ActorName: actorName,
			ActorUID:  actorUID,
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		return "", time.Time{}, err
	}
	return signed, exp, nil
}

func (s *KagentSupervisor) upstreamHTTPTransport() *http.Transport {
	pool := x509.NewCertPool()
	if len(s.pki.CABundlePEM) > 0 {
		pool.AppendCertsFromPEM(s.pki.CABundlePEM)
	} else if len(s.pki.CACertPEM) > 0 {
		pool.AppendCertsFromPEM(s.pki.CACertPEM)
	}
	return &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
}

func (s *KagentSupervisor) startControlVirtualFallbackProxy(port int) error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	target, _ := url.Parse(s.ControllerURL)
	h2cTransport := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	http1Transport := &http.Transport{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cloned := r.Clone(r.Context())
		cloned.RequestURI = ""
		cloned.URL.Scheme = target.Scheme
		cloned.URL.Host = target.Host
		cloned.Host = target.Host
		var tr http.RoundTripper = http1Transport
		if r.ProtoMajor == 2 {
			tr = h2cTransport
		}
		resp, err := tr.RoundTrip(cloned)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		copyHTTPResponse(w, resp)
	})
	srv := &http.Server{Handler: h2c.NewHandler(handler, &http2.Server{}), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	s.httpServers = append(s.httpServers, srv)
	if ln6, err6 := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port)); err6 == nil {
		srv6 := &http.Server{Handler: srv.Handler, ReadHeaderTimeout: 10 * time.Second}
		go func() { _ = srv6.Serve(ln6) }()
		s.httpServers = append(s.httpServers, srv6)
	}
	return nil
}

// processLog is where a kagent process writes: its log file under logs/kagent, kept across its restarts as an app's
// log is (podrunner.go), and the buffer its readiness error quotes. A kagent process whose decisions are not on disk
// leaves a session's recovery (a turn failed or left running after a restart) without the evidence of why.
func (s *KagentSupervisor) processLog(name string, readiness *bytes.Buffer) (io.Writer, error) {
	dir := filepath.Join(s.stateDir, "logs", "kagent")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating the kagent log directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("opening the %s log: %w", name, err)
	}
	fmt.Fprintf(f, "=== %s start ts=%s ===\n", name, time.Now().UTC().Format(time.RFC3339))
	return io.MultiWriter(f, readiness), nil
}

func (s *KagentSupervisor) startIdPServer(ctx context.Context, port int, poolPath, bundlePath string) error {
	var logBuf bytes.Buffer
	cmd := exec.Command(s.resolved.IdPServerBin,
		"--issuer", s.IdPIssuerURL,
		"--actor-id-jwt-pool", poolPath,
		"--listen-address", fmt.Sprintf("127.0.0.1:%d", port),
		"--server-cred-bundle", bundlePath,
		"--log-level", "info",
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := s.processLog("ate-idp-server", &logBuf)
	if err != nil {
		return err
	}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting ate-idp-server: %w", err)
	}
	proc := &supervisedProc{name: "ate-idp-server", cmd: cmd, log: &logBuf}
	s.procsMu.Lock()
	s.procs["ate-idp-server"] = proc
	s.procsMu.Unlock()

	return waitHTTPSReady(ctx, s.IdPIssuerURL+"/.well-known/openid-configuration", s.pki.CACertPEM, 15*time.Second, proc)
}

func (s *KagentSupervisor) startController(ctx context.Context, port int, cfgPath string) error {
	var logBuf bytes.Buffer
	cmd := exec.Command(s.resolved.ControllerBin, "--config", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	kc := s.controllerKubeconfig
	if kc == "" {
		kc = s.kubeconfigPath
	}
	envVars := map[string]string{
		"KUBECONFIG": kc,
	}
	if s.s3 != nil {
		envVars["AWS_ACCESS_KEY_ID"] = s.s3.AccessKeyID
		envVars["AWS_SECRET_ACCESS_KEY"] = s.s3.SecretKey
		if s.s3.Region != "" {
			envVars["AWS_REGION"] = s.s3.Region
		}
		envVars["AWS_EC2_METADATA_DISABLED"] = "true"
	}
	if s.pki != nil && s.pki.CACertPath != "" {
		envVars["SSL_CERT_FILE"] = s.pki.CACertPath
	}
	cmd.Env = mergeEnv(envVars)
	out, err := s.processLog("kagent-controller", &logBuf)
	if err != nil {
		return err
	}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting kagent-controller: %w", err)
	}
	proc := &supervisedProc{name: "kagent-controller", cmd: cmd, log: &logBuf}
	s.procsMu.Lock()
	s.procs["kagent-controller"] = proc
	s.procsMu.Unlock()

	if err := waitHTTPReady(ctx, fmt.Sprintf("http://127.0.0.1:%d/.well-known/jwks.json", port), 30*time.Second, proc); err != nil {
		return fmt.Errorf("%w\nlogs:\n%s", err, tailLines(logBuf.String(), 40))
	}
	return nil
}

func (s *KagentSupervisor) writeControllerConfig(cfgPath string, ctrlPort int, ownerURLFile, ownerRole, rwURLFile, rwRole, pushKeyPath string) error {
	cfg := map[string]any{
		"kubernetes": map[string]any{
			"namespace":        s.Namespace,
			"watch_namespaces": []string{s.Namespace},
			"leader_election":  false,
		},
		"server": map[string]any{
			"bind_address":    fmt.Sprintf("127.0.0.1:%d", ctrlPort),
			"grpc_reflection": true,
			"auth": map[string]any{
				"mode": "insecure",
				"service_account": map[string]any{
					"authority": "local",
				},
			},
		},
		"database": map[string]any{
			"owner":          map[string]any{"url_file": ownerURLFile, "role": ownerRole},
			"read_write":     map[string]any{"url_file": rwURLFile, "role": rwRole},
			"vector_enabled": false,
		},
		"substrate": map[string]any{
			"api_endpoint":     s.AteAPIAddr,
			"router_url":       s.RouterURL,
			"actor_jwt_issuer": s.IdPIssuerURL,
			"ca_file":          s.pki.CACertPath,
		},
		"gateway": map[string]any{
			"public_url": s.ControllerURL,
		},
		"push": map[string]any{
			"issuer":                   s.ControllerURL,
			"signing_private_key_file": pushKeyPath,
			"allow_http":               true,
			"allow_private_networks":   true,
		},
		"metrics": map[string]any{
			"bind_address": "0",
		},
		"logging": map[string]any{
			"level": "info",
		},
		"sessions": map[string]any{
			"automatic_recovery": true,
			// A consumer session's sandbox, workspace and databases live as long as its kagent Session:
			// an idle Session is deleted after seven days, stated here rather than left to kagent's default.
			"idle_ttl": "604800s",
		},
		"runtime_defaults": map[string]any{
			"cpu":               "1",
			"memory":            "1Gi",
			"control_plane_url": s.ControlVirtualURL,
			"gateway_url":       s.ControlVirtualURL,
			"logging":           map[string]any{"level": "info"},
		},
	}
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	return os.WriteFile(cfgPath, raw, 0o600)
}

func (s *KagentSupervisor) ensureCallerServiceAccountToken(ctx context.Context, secDir string) (string, error) {
	saName := "kagent-caller"
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: s.Namespace}}
	if _, err := s.clientset.CoreV1().ServiceAccounts(s.Namespace).Create(ctx, sa, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	tokenPath := filepath.Join(secDir, "caller-token")
	mint := func() (time.Time, error) {
		expSec := int64(3600 * 24)
		tr, err := s.clientset.CoreV1().ServiceAccounts(s.Namespace).CreateToken(ctx, saName, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				Audiences:         []string{"kagent-invocation"},
				ExpirationSeconds: &expSec,
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return time.Time{}, err
		}
		tmp := tokenPath + ".tmp"
		if err := os.WriteFile(tmp, []byte(tr.Status.Token), 0o600); err != nil {
			return time.Time{}, err
		}
		if err := os.Rename(tmp, tokenPath); err != nil {
			return time.Time{}, err
		}
		expAt := tr.Status.ExpirationTimestamp.Time
		if expAt.IsZero() {
			expAt = time.Now().Add(time.Duration(expSec) * time.Second)
		}
		return expAt, nil
	}
	expiresAt, err := mint()
	if err != nil {
		return "", err
	}
	go func() {
		for {
			renewAt := expiresAt.Add(-12 * time.Hour)
			if !sleepUntilWallClock(ctx, nil, renewAt, 30*time.Second) {
				return
			}
			if nextExp, err := mint(); err == nil {
				expiresAt = nextExp
			} else {
				expiresAt = time.Now().Add(12*time.Hour + 30*time.Second)
			}
		}
	}()
	return tokenPath, nil
}

func ensureStableCallerUID(secDir string) (string, error) {
	uidPath := filepath.Join(secDir, "caller-uid")
	if raw, err := os.ReadFile(uidPath); err == nil {
		if uid := strings.TrimSpace(string(raw)); uid != "" {
			return uid, nil
		}
	}
	uid := newUID()
	tmp := uidPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(uid+"\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, uidPath); err != nil {
		return "", err
	}
	return uid, nil
}

func (s *KagentSupervisor) startControllerKubeProxy(usedPorts map[int]bool) (string, error) {
	if s.restCfg == nil {
		return "", fmt.Errorf("restCfg is required")
	}
	targetURL, err := url.Parse(s.restCfg.Host)
	if err != nil {
		return "", fmt.Errorf("parsing kube-apiserver URL %q: %w", s.restCfg.Host, err)
	}
	transport, err := rest.TransportFor(s.restCfg)
	if err != nil {
		return "", fmt.Errorf("building kube-apiserver transport: %w", err)
	}
	proxyPort, err := FindAvailablePort(s.preferredPorts.CtrlKubeProxy, usedPorts, os.Stderr)
	if err != nil {
		return "", err
	}
	usedPorts[proxyPort] = true
	s.allocatedPorts.CtrlKubeProxy = proxyPort
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", proxyPort))
	if err != nil {
		return "", err
	}

	expectedUser := "system:serviceaccount:" + s.Namespace + ":kagent-caller"
	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = targetURL.Scheme
			req.URL.Host = targetURL.Host
			if req.Method == http.MethodPost && req.URL.Path == "/apis/authentication.k8s.io/v1/tokenreviews" {
				req.Header.Set("Accept", "application/json")
				req.Header.Del("Accept-Encoding")
			}
		},
		Transport:     transport,
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			if resp.Request == nil || resp.Request.Method != http.MethodPost || resp.Request.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" {
				return nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil
			}
			body, rErr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rErr != nil {
				return rErr
			}
			var tr authenticationv1.TokenReview
			if uErr := json.Unmarshal(body, &tr); uErr == nil && tr.Status.Authenticated && tr.Status.User.Username == expectedUser && s.CallerUID != "" {
				tr.Status.User.UID = s.CallerUID
				if updated, mErr := json.Marshal(&tr); mErr == nil {
					body = updated
				}
			}
			resp.Body = io.NopCloser(bytes.NewReader(body))
			resp.ContentLength = int64(len(body))
			resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
			return nil
		},
	}
	srv := &http.Server{Handler: proxy, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	s.httpServers = append(s.httpServers, srv)

	kcPath := filepath.Join(s.dir, "controller-kubeconfig")
	if err := writeKubeconfig(&rest.Config{Host: "http://" + ln.Addr().String()}, kcPath); err != nil {
		return "", err
	}
	return kcPath, nil
}

func (s *KagentSupervisor) ensureDefaultWorkerPool(ctx context.Context) error {
	poolName := strings.TrimSpace(s.cfg.Kagent.WorkerPoolName)
	if poolName == "" {
		return fmt.Errorf("KagentConfigIncomplete: kagent.workerPoolName is required")
	}
	wp := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "ate.dev/v1",
			"kind":       "WorkerPool",
			"metadata": map[string]any{
				"name":      poolName,
				"namespace": s.Namespace,
				"labels": map[string]any{
					"kagent.dev/worker-pool-name":      poolName,
					"kagent.dev/worker-pool-namespace": s.Namespace,
				},
			},
			"spec": map[string]any{
				"replicas":    int64(1),
				"workerImage": "go.ate.dev/substrate/cmd/ateworker-gvisor:" + substrateGitCommit,
				"sandboxClasses": []any{
					map[string]any{
						"name":      "gvisor",
						"configRef": map[string]any{"name": "gvisor-default"},
					},
				},
			},
		},
	}
	wp.SetGroupVersionKind(schema.GroupVersionKind{Group: "ate.dev", Version: "v1", Kind: "WorkerPool"})
	err := s.k8sClient.Create(ctx, wp)
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func provisionKagentDatabase(ctx context.Context, adminURL string, cfg Config, secDir string) (ownerURL, rwURL, ownerRole, rwRole string, err error) {
	dbName := emuDatabaseName(cfg.TenantID, cfg.AppID, "kagent")
	ownerRole = dbName + "_owner"
	rwRole = dbName + "_rw"
	ownerPW, err := loadOrCreatePasswordFile(filepath.Join(secDir, "db-owner-pass"))
	if err != nil {
		return "", "", "", "", err
	}
	rwPW, err := loadOrCreatePasswordFile(filepath.Join(secDir, "db-rw-pass"))
	if err != nil {
		return "", "", "", "", err
	}
	for _, stmt := range []string{
		fmt.Sprintf(`DO $$ BEGIN CREATE ROLE %s WITH LOGIN PASSWORD '%s'; EXCEPTION WHEN duplicate_object THEN ALTER ROLE %s WITH PASSWORD '%s'; END $$`, quotePGIdent(ownerRole), ownerPW, quotePGIdent(ownerRole), ownerPW),
		fmt.Sprintf(`DO $$ BEGIN CREATE ROLE %s WITH LOGIN PASSWORD '%s'; EXCEPTION WHEN duplicate_object THEN ALTER ROLE %s WITH PASSWORD '%s'; END $$`, quotePGIdent(rwRole), rwPW, quotePGIdent(rwRole), rwPW),
	} {
		if err := execPostgresSQL(ctx, adminURL, stmt); err != nil {
			return "", "", "", "", err
		}
	}
	_ = execPostgresSQL(ctx, adminURL, fmt.Sprintf(`CREATE DATABASE %s OWNER %s`, quotePGIdent(dbName), quotePGIdent(ownerRole)))

	dbAdminURL, err := replaceURLDatabase(adminURL, dbName)
	if err != nil {
		return "", "", "", "", err
	}
	for _, stmt := range []string{
		fmt.Sprintf(`GRANT ALL PRIVILEGES ON DATABASE %s TO %s`, quotePGIdent(dbName), quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s`, quotePGIdent(dbName), quotePGIdent(rwRole)),
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS kagent AUTHORIZATION %s`, quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT ALL ON SCHEMA kagent TO %s`, quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA kagent TO %s`, quotePGIdent(rwRole)),
		fmt.Sprintf(`GRANT USAGE, CREATE ON SCHEMA public TO %s`, quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO %s`, quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA kagent GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA kagent GRANT USAGE, SELECT ON SEQUENCES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
	} {
		if err := execPostgresSQL(ctx, dbAdminURL, stmt); err != nil {
			return "", "", "", "", err
		}
	}

	u, err := url.Parse(adminURL)
	if err != nil {
		return "", "", "", "", err
	}
	makeURL := func(user, pass string) string {
		nu := *u
		nu.User = url.UserPassword(user, pass)
		nu.Path = "/" + dbName
		return nu.String()
	}
	return makeURL(ownerRole, ownerPW), makeURL(rwRole, rwPW), ownerRole, rwRole, nil
}

func loadOrCreatePasswordFile(path string) (string, error) {
	if raw, err := os.ReadFile(path); err == nil {
		if pw := strings.TrimSpace(string(raw)); pw != "" {
			return pw, nil
		}
	}
	pw := "kagent_" + randomHex(16)
	if err := os.WriteFile(path, []byte(pw+"\n"), 0o600); err != nil {
		return "", err
	}
	return pw, nil
}

func loadOrCreateIDPPool(poolPath string) (*ecdsa.PrivateKey, string, error) {
	type serializedAuthority struct {
		ID              string `json:"ID"`
		Algorithm       string `json:"Algorithm"`
		SigningKeyPKCS8 []byte `json:"SigningKeyPKCS8"`
	}
	type serializedPool struct {
		Authorities      []*serializedAuthority `json:"Authorities"`
		ActiveForSigning string                 `json:"ActiveForSigning"`
	}

	if raw, err := os.ReadFile(poolPath); err == nil {
		var sp serializedPool
		if json.Unmarshal(raw, &sp) == nil && len(sp.Authorities) > 0 {
			a := sp.Authorities[0]
			if kAny, pErr := x509.ParsePKCS8PrivateKey(a.SigningKeyPKCS8); pErr == nil {
				if ek, ok := kAny.(*ecdsa.PrivateKey); ok {
					return ek, a.ID, nil
				}
			}
		}
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, "", err
	}
	spki, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(spki)
	kid := base64.RawURLEncoding.EncodeToString(sum[:8])
	if kid == "" {
		kid = hex.EncodeToString(sum[:8])
	}
	pool := serializedPool{
		Authorities: []*serializedAuthority{{
			ID:              kid,
			Algorithm:       "ES256",
			SigningKeyPKCS8: pkcs8,
		}},
		ActiveForSigning: kid,
	}
	raw, err := json.Marshal(pool)
	if err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(poolPath, raw, 0o600); err != nil {
		return nil, "", err
	}
	return priv, kid, nil
}

func ensureEd25519PushKeyPEM(path string) error {
	if raw, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		return nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	return os.WriteFile(path, pemBytes, 0o600)
}

func buildPKCS8CredentialBundle(serverCertPEM, serverKeyPEM, caCertPEM []byte) ([]byte, error) {
	keyBlk, _ := pem.Decode(serverKeyPEM)
	if keyBlk == nil {
		return nil, fmt.Errorf("decoding server key PEM")
	}
	privAny, err := x509.ParsePKCS8PrivateKey(keyBlk.Bytes)
	if err != nil {
		ecKey, ecErr := x509.ParseECPrivateKey(keyBlk.Bytes)
		if ecErr != nil {
			return nil, fmt.Errorf("parsing server key (%w / %w)", err, ecErr)
		}
		privAny = ecKey
	}
	pkcs8DER, err := x509.MarshalPKCS8PrivateKey(privAny)
	if err != nil {
		return nil, fmt.Errorf("marshaling server key as PKCS8: %w", err)
	}
	var out bytes.Buffer
	out.Write(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8DER}))
	out.Write(serverCertPEM)
	if len(serverCertPEM) > 0 && serverCertPEM[len(serverCertPEM)-1] != '\n' {
		out.WriteByte('\n')
	}
	if len(caCertPEM) > 0 {
		out.Write(caCertPEM)
		if caCertPEM[len(caCertPEM)-1] != '\n' {
			out.WriteByte('\n')
		}
	}
	return out.Bytes(), nil
}
