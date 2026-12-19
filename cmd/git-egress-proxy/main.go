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

	"github.com/kamarkat/kamarkat/internal/platform/gitproxy"
	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	var (
		listenAddr   = flag.String("listen", ":8080", "Address to listen on")
		upstreamRaw  = flag.String("upstream", "https://github.com", "Upstream Git origin URL")
		namespace    = flag.String("namespace", "", "Optional namespace to scope GitHubRepoToken watches")
		kagentAPI    = flag.String("kagent-api", os.Getenv("KAGENT_API_URL"), "kagent API endpoint for AgentIdentityService")
		kagentCAFile = flag.String("kagent-ca-file", os.Getenv("KAGENT_CA_FILE"), "Optional CA bundle path for kagent API TLS")
	)
	flag.Parse()

	upstreamURL, err := url.Parse(*upstreamRaw)
	if err != nil {
		log.Fatalf("invalid --upstream: %v", err)
	}
	var kagentCAPEM []byte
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
		Upstream:  upstreamURL,
		K8s:       k8sClient,
		Clientset: clientset,
		Namespace: *namespace,
		Resolver: &gitproxy.KagentIdentityResolver{
			Endpoint: *kagentAPI,
			CAPEM:    kagentCAPEM,
		},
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
