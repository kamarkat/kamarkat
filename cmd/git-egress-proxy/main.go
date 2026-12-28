package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"github.com/kamarkat/kamarkat/internal/platform/gitproxy"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	var (
		listenAddr   = flag.String("listen", ":8080", "Address to listen on")
		githubRaw    = flag.String("upstream-github", "https://github.com", "Git origin of the github host; empty when this proxy serves no github repositories")
		giteaRaw     = flag.String("upstream-gitea", os.Getenv("GITEA_URL"), "Git origin of the gitea host; empty when this proxy serves no gitea repositories")
		namespace    = flag.String("namespace", "", "Optional namespace to scope RepositoryToken watches")
		kagentAPI    = flag.String("kagent-api", os.Getenv("KAGENT_API_URL"), "kagent API endpoint for AgentIdentityService")
		kagentCAFile = flag.String("kagent-ca-file", os.Getenv("KAGENT_CA_FILE"), "Optional CA bundle path for kagent API TLS")
		actorIssuer  = flag.String("actor-issuer", os.Getenv("ACTOR_JWT_ISSUER"), "Issuer of the platform's Actor JWTs (required)")
		actorJWKS    = flag.String("actor-jwks-url", os.Getenv("ACTOR_JWKS_URL"), "JWKS URL of the Actor JWT issuer (required)")
		authzURL     = flag.String("authorizer-url", os.Getenv("AUTHORIZER_URL"), "The application's OpenFGA authorizer (ADR-121) (required)")
		authzToken   = flag.String("authorizer-token-file", os.Getenv("AUTHORIZER_TOKEN_FILE"), "File holding the authorizer caller credential (required)")
	)
	flag.Parse()

	// The proxy authorizes every request (ADR-126 §2): without these it would refuse everything, so it does not start.
	for name, v := range map[string]string{"--actor-issuer": *actorIssuer, "--actor-jwks-url": *actorJWKS, "--authorizer-url": *authzURL, "--authorizer-token-file": *authzToken} {
		if v == "" {
			log.Fatalf("%s is required", name)
		}
	}
	upstreams := map[string]gitproxy.Upstream{}
	for host, raw := range map[string]string{"github": *githubRaw, "gitea": *giteaRaw} {
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil {
			log.Fatalf("invalid --upstream-%s: %v", host, err)
		}
		upstreams[host] = gitproxy.Upstream{URL: u}
	}
	if len(upstreams) == 0 {
		log.Fatalf("no repository host: set --upstream-github or --upstream-gitea")
	}
	var kagentCAPEM []byte
	var err error
	if *kagentCAFile != "" {
		kagentCAPEM, err = os.ReadFile(*kagentCAFile)
		if err != nil {
			log.Fatalf("reading --kagent-ca-file: %v", err)
		}
	}

	restCfg := ctrl.GetConfigOrDie()
	scheme := runtime.NewScheme()
	if err := computev1alpha1.AddToScheme(scheme); err != nil {
		log.Fatalf("AddToScheme: %v", err)
	}
	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		log.Fatalf("creating k8s client: %v", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		log.Fatalf("creating clientset: %v", err)
	}

	proxy := &gitproxy.Proxy{
		Upstreams: upstreams,
		K8s:       k8sClient,
		Clientset: clientset,
		Namespace: *namespace,
		Resolver: &gitproxy.KagentIdentityResolver{
			Endpoint: *kagentAPI,
			CAPEM:    kagentCAPEM,
		},
		Actors: &gitproxy.JWKSActorVerifier{
			Issuer:   *actorIssuer,
			JWKSURL:  *actorJWKS,
			Audience: "kagent-agent-info",
			HTTP:     &http.Client{Timeout: 10 * time.Second},
		},
		Authorizer: &gitproxy.OpenFGAAuthorizer{URL: *authzURL, TokenFile: *authzToken},
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *listenAddr,
		Handler:           proxy.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		os.Stderr.WriteString(err.Error() + "\n")
		os.Exit(1)
	}
}
