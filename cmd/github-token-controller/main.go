package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/githubtoken"
	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	var (
		appID      = flag.String("github-app-id", os.Getenv("GITHUB_APP_ID"), "GitHub App ID")
		keyFile    = flag.String("github-app-key-file", os.Getenv("GITHUB_APP_PRIVATE_KEY_FILE"), "Path to GitHub App RSA private key PEM")
		apiURL     = flag.String("github-api-url", "https://api.github.com", "GitHub REST API base URL")
		namespace  = flag.String("namespace", "", "Optional namespace to scope GitHubRepoToken watches")
		interval   = flag.Duration("interval", 15*time.Second, "Reconcile/renewal poll interval")
	)
	flag.Parse()

	if *appID == "" || *keyFile == "" {
		log.Fatal("--github-app-id and --github-app-key-file are required")
	}
	keyPEM, err := os.ReadFile(*keyFile)
	if err != nil {
		log.Fatalf("reading GitHub App private key: %v", err)
	}
	privKey, err := githubtoken.ParseRSAPrivateKeyPEM(keyPEM)
	if err != nil {
		log.Fatalf("parsing GitHub App private key: %v", err)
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reconciler := &githubtoken.Reconciler{
		K8s:       k8sClient,
		Clientset: clientset,
		Minter: &githubtoken.GitHubAppMinter{
			APIBaseURL: *apiURL,
			AppID:      *appID,
			PrivateKey: privKey,
		},
		Namespace: *namespace,
		Interval:  *interval,
	}
	reconciler.Run(ctx)
}
