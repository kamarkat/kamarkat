package local

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"sigs.k8s.io/yaml"
)

const (
	// PinnedRegistryImage is the CNCF Distribution registry pinned by digest (C3).
	PinnedRegistryImage = "docker.io/library/registry:2.8.3@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"

	// PinnedGiteaImage is rootless Gitea pinned by digest.
	PinnedGiteaImage = "docker.io/gitea/gitea:1.23.8-rootless@sha256:331875f35bdcc3c1110fc8410a4e809e3103ebb091ef424fec2df53ac1b658fc"

	// PinnedSeaweedFSImage is Apache-2.0 SeaweedFS pinned by digest (replaces AGPL MinIO per C2).
	PinnedSeaweedFSImage = "docker.io/chrislusf/seaweedfs:3.85@sha256:49312939c00c01e5ee6afbd7d728b18027821d3764c35a797a72acd4fdf3296a"

	// LocalInfraNamespace holds in-cluster local parity substitutes (SeaweedFS).
	LocalInfraNamespace = "platform-local-infra"

	// LocalClusterIssuer is the cert-manager ClusterIssuer backed by mkcert CA.
	LocalClusterIssuer = "mkcert-ca"
)

// RegistryContainerName returns the Docker container name for the instance's local OCI registry.
func RegistryContainerName(instanceName string) string {
	return "kakt-local-registry-" + instanceName
}

// GiteaContainerName returns the Docker container name for the instance's Gitea container.
func GiteaContainerName(instanceName string) string {
	return "kakt-local-gitea-" + instanceName
}

// EnsureRegistry starts or reuses the per-instance TLS Docker registry on the
// `kind` network and configures containerd inside the kind nodes to trust its CA.
func EnsureRegistry(ctx context.Context, kindBin, clusterName, instanceDir, instanceName string, hostPort int, kubeconfigPath string) (*RegistryTLS, error) {
	tlsFiles, err := EnsureRegistryTLS(instanceDir, instanceName)
	if err != nil {
		return nil, err
	}
	name := RegistryContainerName(instanceName)
	running, exists, err := inspectDockerContainer(ctx, name)
	if err != nil {
		return nil, err
	}
	if exists && !registryContainerUsesTLS(ctx, name, tlsFiles.Dir) {
		if out, rerr := exec.CommandContext(ctx, "docker", "rm", "-f", name).CombinedOutput(); rerr != nil {
			return nil, fmt.Errorf("remove non-TLS registry container %s: %w\n%s", name, rerr, strings.TrimSpace(string(out)))
		}
		exists = false
		running = false
	} else if exists && running {
		// Reload leaf cert in case EnsureRegistryTLS rotated or expanded SANs.
		if out, rerr := exec.CommandContext(ctx, "docker", "restart", name).CombinedOutput(); rerr != nil {
			return nil, fmt.Errorf("restart local registry %s: %w\n%s", name, rerr, strings.TrimSpace(string(out)))
		}
	}
	if !exists {
		args := []string{
			"run", "-d", "--restart=always",
			"--name", name,
			"--network", "kind",
			"-p", fmt.Sprintf("127.0.0.1:%d:5000", hostPort),
			"-v", fmt.Sprintf("%s:/certs:ro", tlsFiles.Dir),
			"-e", "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/server.crt",
			"-e", "REGISTRY_HTTP_TLS_KEY=/certs/server.key",
			PinnedRegistryImage,
		}
		if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("start local registry %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
	} else if !running {
		if out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("restart local registry %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
	}
	if err := ensureConnectedToKindNetwork(ctx, name); err != nil {
		return nil, err
	}
	if err := waitHTTPSReady(ctx, fmt.Sprintf("https://127.0.0.1:%d/v2/", hostPort), tlsFiles.CACertPath, 30*time.Second); err != nil {
		return nil, fmt.Errorf("wait for local registry TLS readiness: %w", err)
	}
	if err := ConfigureRegistryOnNodes(ctx, kindBin, clusterName, kubeconfigPath, name, hostPort, tlsFiles.CACertPEM); err != nil {
		return nil, err
	}
	return tlsFiles, nil
}

func registryContainerUsesTLS(ctx context.Context, name, caDir string) bool {
	out, err := exec.CommandContext(ctx, "docker", "inspect", name, "-f", "{{json .Config.Env}}|{{json .Mounts}}").Output()
	if err != nil {
		return false
	}
	s := string(out)
	return strings.Contains(s, "REGISTRY_HTTP_TLS_CERTIFICATE=/certs/server.crt") &&
		strings.Contains(s, "REGISTRY_HTTP_TLS_KEY=/certs/server.key") &&
		strings.Contains(s, filepath.Clean(caDir))
}

// GiteaEndpoint holds the host and in-cluster URLs and credentials for an instance Gitea server.
type GiteaEndpoint struct {
	ContainerName string
	HostURL       string
	ClusterURL    string
	AdminUser     string
	AdminPassword string
	APIToken      string
}

// EnsureGitea starts or reuses a per-instance rootless Gitea container connected to the
// `kind` network, ensures the admin user and API token exist, and returns both host and
// in-cluster URLs so ArgoCD and repo-host clients can reach the same repositories.
func EnsureGitea(ctx context.Context, instanceName, dataDir string, hostPort int, adminUser, adminPassword, existingToken string) (*GiteaEndpoint, error) {
	if adminUser == "" {
		adminUser = "kamarkat"
	}
	if adminPassword == "" {
		adminPassword = "kamarkat-local-password"
	}
	name := GiteaContainerName(instanceName)
	hostURL := fmt.Sprintf("http://127.0.0.1:%d", hostPort)
	clusterURL := LocalGiteaClusterURL()

	giteaData := filepath.Join(dataDir, "gitea")
	if err := os.MkdirAll(giteaData, 0o700); err != nil {
		return nil, fmt.Errorf("create gitea data dir: %w", err)
	}

	running, exists, err := inspectDockerContainer(ctx, name)
	if err != nil {
		return nil, err
	}
	if !exists {
		args := []string{
			"run", "-d", "--restart=always",
			"--name", name,
			"--network", "kind",
			"-p", fmt.Sprintf("127.0.0.1:%d:3000", hostPort),
			"-v", fmt.Sprintf("%s:/var/lib/gitea", giteaData),
			"-e", "GITEA__security__INSTALL_LOCK=true",
			"-e", "GITEA__server__DOMAIN=127.0.0.1",
			"-e", fmt.Sprintf("GITEA__server__ROOT_URL=%s/", hostURL),
			"-e", "GITEA__server__HTTP_PORT=3000",
			"-e", "GITEA__database__DB_TYPE=sqlite3",
			"-e", "GITEA__database__PATH=/var/lib/gitea/data/gitea.db",
			"-e", "GITEA__service__DISABLE_REGISTRATION=true",
			"-e", "GITEA__webhook__ALLOWED_HOST_LIST=private,loopback,*",
			PinnedGiteaImage,
		}
		if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("start Gitea container %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
	} else if !running {
		if out, err := exec.CommandContext(ctx, "docker", "start", name).CombinedOutput(); err != nil {
			return nil, fmt.Errorf("restart Gitea container %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
	}
	if err := ensureConnectedToKindNetwork(ctx, name); err != nil {
		return nil, err
	}

	if err := waitHTTPReady(ctx, hostURL+"/api/v1/version", 90*time.Second); err != nil {
		return nil, fmt.Errorf("wait for Gitea HTTP readiness: %w", err)
	}

	if err := ensureGiteaAdminUser(ctx, name, adminUser, adminPassword); err != nil {
		return nil, err
	}

	token := existingToken
	if token == "" || !giteaTokenValid(ctx, hostURL, token) {
		token, err = createGiteaAPIToken(ctx, hostURL, adminUser, adminPassword, "kakt-local-"+instanceName)
		if err != nil {
			return nil, err
		}
	}

	return &GiteaEndpoint{
		ContainerName: name,
		HostURL:       hostURL,
		ClusterURL:    clusterURL,
		AdminUser:     adminUser,
		AdminPassword: adminPassword,
		APIToken:      token,
	}, nil
}

func ensureGiteaAdminUser(ctx context.Context, containerName, user, password string) error {
	// Attempt creation directly; ignore "already exists" on warm restarts.
	out, err := exec.CommandContext(ctx, "docker", "exec", containerName,
		"gitea", "admin", "user", "create",
		"--admin",
		"--username", user,
		"--password", password,
		"--email", user+"@localtest.me",
		"--must-change-password=false",
	).CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "already exists") || strings.Contains(msg, "user name has already been used") {
			return nil
		}
		return fmt.Errorf("create Gitea admin user %s: %w\n%s", user, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func giteaTokenValid(ctx context.Context, hostURL, token string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hostURL+"/api/v1/user", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "token "+token)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func createGiteaAPIToken(ctx context.Context, hostURL, user, password, tokenName string) (string, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	authHeader := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))

	// Delete any prior token with the same name so creation is idempotent on token rotation.
	listReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/users/%s/tokens", hostURL, user), nil)
	if err != nil {
		return "", err
	}
	listReq.Header.Set("Authorization", authHeader)
	if resp, err := client.Do(listReq); err == nil {
		var tokens []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		if resp.StatusCode == http.StatusOK {
			_ = json.NewDecoder(resp.Body).Decode(&tokens)
		}
		resp.Body.Close()
		for _, tok := range tokens {
			if tok.Name == tokenName {
				delReq, _ := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/api/v1/users/%s/tokens/%d", hostURL, user, tok.ID), nil)
				delReq.Header.Set("Authorization", authHeader)
				if delResp, derr := client.Do(delReq); derr == nil {
					delResp.Body.Close()
				}
			}
		}
	}

	body, _ := json.Marshal(map[string]any{
		"name":   tokenName,
		"scopes": []string{"all"},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/api/v1/users/%s/tokens", hostURL, user), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("create Gitea API token: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("create Gitea API token HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var created struct {
		SHA1 string `json:"sha1"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.SHA1 == "" {
		return "", fmt.Errorf("decode Gitea token response: %s", strings.TrimSpace(string(raw)))
	}
	return created.SHA1, nil
}

// EnsureSeaweedFS installs single-node Apache-2.0 SeaweedFS with the S3 gateway enabled
// inside namespace `platform-local-infra` and exposes `seaweedfs-s3` on cluster port 8333
// (plus optional host NodePort).
func EnsureSeaweedFS(ctx context.Context, kubeconfigPath, accessKey, secretKey string, s3NodePort int) error {
	if accessKey == "" {
		accessKey = "kamarkat-local-s3"
	}
	if secretKey == "" {
		secretKey = "kamarkat-local-s3-secret"
	}
	s3Cfg := map[string]any{
		"identities": []map[string]any{
			{
				"name": "kamarkat-local",
				"credentials": []map[string]string{
					{"accessKey": accessKey, "secretKey": secretKey},
				},
				"actions": []string{"Admin", "Read", "List", "Tagging", "Write"},
			},
		},
	}
	s3CfgJSON, err := json.MarshalIndent(s3Cfg, "", "  ")
	if err != nil {
		return err
	}

	svcType := "ClusterIP"
	nodePortLine := ""
	if s3NodePort > 0 {
		svcType = "NodePort"
		nodePortLine = fmt.Sprintf("      nodePort: %d\n", s3NodePort)
	}

	manifests := fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
---
apiVersion: v1
kind: Secret
metadata:
  name: seaweedfs-s3-config
  namespace: %[1]s
type: Opaque
stringData:
  s3.json: |
%[2]s
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: seaweedfs-data
  namespace: %[1]s
spec:
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 10Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: seaweedfs-s3
  namespace: %[1]s
  labels:
    app.kubernetes.io/name: seaweedfs-s3
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: seaweedfs-s3
  template:
    metadata:
      labels:
        app.kubernetes.io/name: seaweedfs-s3
    spec:
      nodeSelector:
        workload-location: on-prem
      containers:
        - name: seaweedfs
          image: %[3]s
          args:
            - server
            - -dir=/data
            - -s3
            - -s3.port=8333
            - -s3.config=/etc/seaweedfs/s3.json
          ports:
            - name: s3
              containerPort: 8333
            - name: master
              containerPort: 9333
            - name: volume
              containerPort: 8080
          readinessProbe:
            tcpSocket:
              port: 8333
            initialDelaySeconds: 1
            periodSeconds: 2
          volumeMounts:
            - name: data
              mountPath: /data
            - name: s3-config
              mountPath: /etc/seaweedfs
              readOnly: true
      volumes:
        - name: data
          persistentVolumeClaim:
            claimName: seaweedfs-data
        - name: s3-config
          secret:
            secretName: seaweedfs-s3-config
---
apiVersion: v1
kind: Service
metadata:
  name: seaweedfs-s3
  namespace: %[1]s
spec:
  type: %[4]s
  selector:
    app.kubernetes.io/name: seaweedfs-s3
  ports:
    - name: s3
      port: 8333
      targetPort: 8333
%[5]s`, LocalInfraNamespace, indentLines(string(s3CfgJSON), 4), PinnedSeaweedFSImage, svcType, nodePortLine)

	if err := kubectlApplyStdin(ctx, kubeconfigPath, manifests); err != nil {
		return fmt.Errorf("apply SeaweedFS manifests: %w", err)
	}
	out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"-n", LocalInfraNamespace, "rollout", "status", "deployment/seaweedfs-s3", "--timeout=180s").CombinedOutput()
	if err != nil {
		return fmt.Errorf("wait for seaweedfs-s3 rollout: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if s3NodePort > 0 {
		if err := waitHTTPReachable(ctx, fmt.Sprintf("http://127.0.0.1:%d/", s3NodePort), 60*time.Second); err != nil {
			return fmt.Errorf("wait for SeaweedFS S3 on 127.0.0.1:%d: %w", s3NodePort, err)
		}
	}
	return nil
}

// EnsureMkcertCA generates (or reuses) a local CA in `<instanceDir>/ca` via mkcert,
// publishes it to cert-manager as ClusterIssuer `mkcert-ca`, and stores the combined
// node root CAs + mkcert CA bundle in ConfigMap `public-tls-trust` in `cert-manager`
// (replicated to platform-edge and platform-observability by Kyverno) and in
// `platform-ops` (mounted directly by kube-sbt, since Kyverno excludes platform-ops).
//
// Because pods mount this ConfigMap with subPath at `/etc/ssl/certs/ca-certificates.crt`,
// Kubernetes does not propagate ConfigMap updates to already-running containers; if the
// mkcert CA is recreated on a running cluster, restart kube-sbt, agentgateway, and grafana
// to pick up the new bundle.
func EnsureMkcertCA(ctx context.Context, mkcertBin, instanceDir, clusterName, kubeconfigPath string) error {
	caDir := filepath.Join(instanceDir, "ca")
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		return fmt.Errorf("create CA dir: %w", err)
	}

	rootCertPath := filepath.Join(caDir, "rootCA.pem")
	rootKeyPath := filepath.Join(caDir, "rootCA-key.pem")
	if !fileExists(rootCertPath) || !fileExists(rootKeyPath) {
		// Generate rootCA.pem and rootCA-key.pem non-interactively in CAROOT without
		// invoking `mkcert -install`, which blocks waiting on a sudo password prompt.
		gen := exec.CommandContext(ctx, mkcertBin,
			"-cert-file", filepath.Join(caDir, "bootstrap-check.crt"),
			"-key-file", filepath.Join(caDir, "bootstrap-check.key"),
			"*.localtest.me", "localhost",
		)
		gen.Env = append(os.Environ(), "CAROOT="+caDir)
		if gout, gerr := gen.CombinedOutput(); gerr != nil {
			return fmt.Errorf("generate mkcert root CA: %w\n%s", gerr, strings.TrimSpace(string(gout)))
		}
		fmt.Printf("[local] Tip: run `kakt local trust --name %s` (or `CAROOT=%s %s -install`) to trust *.localtest.me in your host browser store\n",
			filepath.Base(instanceDir), caDir, mkcertBin)
	}

	caCert, err := os.ReadFile(rootCertPath)
	if err != nil {
		return fmt.Errorf("read mkcert rootCA.pem: %w", err)
	}
	caKey, err := os.ReadFile(rootKeyPath)
	if err != nil {
		return fmt.Errorf("read mkcert rootCA-key.pem: %w", err)
	}

	// Build Secret + ClusterIssuer manifests via sigs.k8s.io/yaml to preserve PEM indentation.
	secretObj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "mkcert-ca-key-pair",
			"namespace": "cert-manager",
		},
		"type": "kubernetes.io/tls",
		"stringData": map[string]string{
			"tls.crt": string(caCert),
			"tls.key": string(caKey),
		},
	}
	issuerObj := map[string]any{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "ClusterIssuer",
		"metadata": map[string]any{
			"name": LocalClusterIssuer,
		},
		"spec": map[string]any{
			"ca": map[string]any{
				"secretName": "mkcert-ca-key-pair",
			},
		},
	}
	nodeContainer := clusterName + "-control-plane"
	sysPEM, sysErr := exec.CommandContext(ctx, "docker", "exec", nodeContainer,
		"cat", "/etc/ssl/certs/ca-certificates.crt").Output()
	if sysErr != nil {
		return fmt.Errorf("read system CA bundle from %s: %w", nodeContainer, sysErr)
	}
	bundlePEM := CombineCABundles(sysPEM, caCert)
	cacertsJKS, jksErr := BuildJavaTruststore(bundlePEM, "changeit")
	if jksErr != nil {
		return fmt.Errorf("build Java truststore: %w", jksErr)
	}
	nsObj := func(ns string) map[string]any {
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name": ns,
				"labels": map[string]string{
					"name":                      ns,
					"topology.platform.io/role": "hub",
				},
			},
		}
	}
	trustConfigMap := func(ns string) map[string]any {
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      constants.PublicTLSTrustConfigMap,
				"namespace": ns,
			},
			"data": map[string]string{
				"ca-certificates.crt": string(bundlePEM),
			},
			"binaryData": map[string][]byte{
				"cacerts": cacertsJKS,
			},
		}
	}
	spokeTrustYAML, cerr := yaml.Marshal(trustConfigMap(constants.NamespaceCertManager))
	if cerr != nil {
		return fmt.Errorf("marshal spoke public-tls-trust ConfigMap: %w", cerr)
	}
	spokeTrustCRS := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      "local-public-tls-trust",
			"namespace": constants.NamespaceCAPI,
		},
		"type": "addons.cluster.x-k8s.io/resource-set",
		"stringData": map[string]string{
			"00-cert-manager-namespace.yaml": "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: cert-manager\n  labels:\n    topology.platform.io/role: spoke\n",
			"10-public-tls-trust.yaml":       string(spokeTrustYAML),
		},
	}
	var docs []string
	for _, obj := range []any{
		secretObj,
		issuerObj,
		nsObj(constants.NamespaceOps),
		nsObj(constants.NamespaceEdge),
		nsObj(constants.NamespaceCAPI),
		trustConfigMap(constants.NamespaceCertManager),
		trustConfigMap(constants.NamespaceOps),
		trustConfigMap(constants.NamespaceEdge),
		spokeTrustCRS,
	} {
		raw, merr := yaml.Marshal(obj)
		if merr != nil {
			return merr
		}
		docs = append(docs, string(raw))
	}

	combined := strings.Join(docs, "---\n")
	if err := kubectlApplyStdin(ctx, kubeconfigPath, combined); err != nil {
		return fmt.Errorf("apply mkcert-ca ClusterIssuer: %w", err)
	}
	return nil
}

// CombineCABundles appends extraCA onto systemPEM with a separating newline.
func CombineCABundles(systemPEM, extraCA []byte) []byte {
	sys := bytes.TrimSpace(systemPEM)
	ext := bytes.TrimSpace(extraCA)
	if len(sys) == 0 {
		if len(ext) == 0 {
			return nil
		}
		return append(append([]byte(nil), ext...), '\n')
	}
	if len(ext) == 0 {
		return append(append([]byte(nil), sys...), '\n')
	}
	out := make([]byte, 0, len(sys)+1+len(ext)+1)
	out = append(out, sys...)
	out = append(out, '\n')
	out = append(out, ext...)
	out = append(out, '\n')
	return out
}

// TeardownSubstitutes removes the per-instance Docker substitutes (Gitea and registry)
// and deletes no shared resources owned by other instances.
func TeardownSubstitutes(ctx context.Context, instanceName string) error {
	var errs []string
	for _, cname := range []string{GiteaContainerName(instanceName), RegistryContainerName(instanceName)} {
		out, err := exec.CommandContext(ctx, "docker", "rm", "-f", "-v", cname).CombinedOutput()
		if err != nil && !strings.Contains(string(out), "No such container") {
			errs = append(errs, fmt.Sprintf("remove %s: %v (%s)", cname, err, strings.TrimSpace(string(out))))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func inspectDockerContainer(ctx context.Context, name string) (running bool, exists bool, err error) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Running}}", name).CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "no such object") || strings.Contains(msg, "no such container") {
			return false, false, nil
		}
		return false, false, fmt.Errorf("docker inspect %s: %w (%s)", name, err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)) == "true", true, nil
}

func ensureConnectedToKindNetwork(ctx context.Context, containerName string) error {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "kind",
		"-f", "{{json .Containers}}").CombinedOutput()
	if err == nil && strings.Contains(string(out), containerName) {
		return nil
	}
	cout, cerr := exec.CommandContext(ctx, "docker", "network", "connect", "kind", containerName).CombinedOutput()
	if cerr != nil && !strings.Contains(strings.ToLower(string(cout)), "already exists") {
		return fmt.Errorf("connect %s to kind network: %w (%s)", containerName, cerr, strings.TrimSpace(string(cout)))
	}
	return nil
}

func waitHTTPReady(ctx context.Context, url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 3 * time.Second}
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			if resp, rerr := client.Do(req); rerr == nil {
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf("timed out waiting for %s", url)
}

func waitHTTPReachable(ctx context.Context, url string, timeout time.Duration) error {
	return waitURLStatus(ctx, &http.Client{Timeout: 3 * time.Second}, url, timeout, false)
}

func waitHTTPSReady(ctx context.Context, url, caCertPath string, timeout time.Duration) error {
	client, err := RegistryHTTPClient(caCertPath)
	if err != nil {
		return err
	}
	return waitURLStatus(ctx, client, url, timeout, true)
}

func waitURLStatus(ctx context.Context, client *http.Client, url string, timeout time.Duration, requireOK bool) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			if resp, rerr := client.Do(req); rerr == nil {
				resp.Body.Close()
				if requireOK && resp.StatusCode >= 200 && resp.StatusCode < 400 {
					return nil
				}
				if !requireOK && resp.StatusCode < 500 {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(1 * time.Second):
		}
	}
	return fmt.Errorf("timed out waiting for HTTP response from %s", url)
}

func kubectlApplyArgs(kubeconfigPath string) []string {
	// Server-side apply avoids client-side last-applied-configuration annotations,
	// which exceed Kubernetes' 262144-byte limit on public-tls-trust (PEM + JKS).
	return []string{
		"--kubeconfig", kubeconfigPath,
		"apply", "--server-side", "--field-manager=kakt-local", "--force-conflicts", "-f", "-",
	}
}

func kubectlApplyStdin(ctx context.Context, kubeconfigPath, manifestYAML string) error {
	cmd := exec.CommandContext(ctx, "kubectl", kubectlApplyArgs(kubeconfigPath)...)
	cmd.Stdin = strings.NewReader(manifestYAML)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl apply: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func indentLines(s string, spaces int) string {
	pad := strings.Repeat(" ", spaces)
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n")
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Substitution documents one platform dependency replaced in local parity mode (WP8).
type Substitution struct {
	Capability string
	Substitute string
	Status     string
}

// LocalSubstitutions returns the canonical list of production capabilities
// replaced locally that `kakt verify` must never report as verified.
func LocalSubstitutions() []Substitution {
	return []Substitution{
		{
			Capability: "Cloud provisioning & load balancer",
			Substitute: "single-node kind cluster (kubeProxyMode: none + hostNetwork)",
			Status:     "not verified locally",
		},
		{
			Capability: "Object-storage region & capacity",
			Substitute: "in-cluster Apache-2.0 SeaweedFS S3 (platform-local-infra)",
			Status:     "not verified locally",
		},
		{
			Capability: "Public ACME TLS & external-dns",
			Substitute: "mkcert-ca ClusterIssuer + *.localtest.me (external-dns disabled)",
			Status:     "not verified locally",
		},
		{
			Capability: "Public certificate trust",
			Substitute: "local CA injected into Grafana, agentgateway and kube-sbt",
			Status:     "not verified locally",
		},
		{
			Capability: "In-cluster hub DNS resolution",
			Substitute: "CoreDNS regex rewrite of *.<hubDomain> to Cilium hub gateway",
			Status:     "not verified locally",
		},
		{
			Capability: "Infisical escrow permissions & token exchange",
			Substitute: "file-backed escrow (~/.kamarkat/local/<name>/escrow)",
			Status:     "not verified locally",
		},
		{
			Capability: "GitHub Actions workflow execution",
			Substitute: "local rootless Gitea repository host",
			Status:     "not verified locally",
		},
		{
			Capability: "ghcr container image authentication",
			Substitute: "pinned public CI digests + kind-attached local registry",
			Status:     "not verified locally",
		},
		{
			Capability: "Preview access",
			Substitute: "preview-access local mode",
			Status:     "not verified locally",
		},
	}
}

// FprintSubstitutionReport writes the WP8 substitution disclosure table.
func FprintSubstitutionReport(w io.Writer) {
	fmt.Fprintln(w, "\n[verify] Local Parity Substitutions (not equivalent to cloud production):")
	for _, s := range LocalSubstitutions() {
		fmt.Fprintf(w, "  - %-46s -> %-54s [%s]\n", s.Capability, s.Substitute, s.Status)
	}
}
