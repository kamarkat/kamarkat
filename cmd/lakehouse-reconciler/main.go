package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kamarkat/kamarkat/internal/platform/lakehouse"
)

// Command entrypoint executed by production Kubernetes lakehouse reconciliation Jobs
// (ADR-118 §3) and sharing the exact same internal/platform/lakehouse implementation as kakt emu.
func main() {
	var (
		namespace     = flag.String("namespace", os.Getenv("POD_NAMESPACE"), "Kubernetes namespace holding the reconciler Lease")
		holderID      = flag.String("holder", os.Getenv("HOSTNAME"), "Lease holder identity")
		lakekeeperURL = flag.String("lakekeeper-url", os.Getenv("LAKEKEEPER_URL"), "Lakekeeper management/catalog base URL")
		tokenEndpoint = flag.String("token-endpoint", os.Getenv("OIDC_TOKEN_ENDPOINT"), "OIDC token endpoint for client_credentials")
		clientIDFile  = flag.String("client-id-file", os.Getenv("OIDC_CLIENT_ID_FILE"), "File containing OIDC client_id")
		secretFile    = flag.String("client-secret-file", os.Getenv("OIDC_CLIENT_SECRET_FILE"), "File containing OIDC client_secret")
		analyticsFile = flag.String("analytics-pg-url-file", os.Getenv("ANALYTICS_PG_URL_FILE"), "File containing analytics PostgreSQL URL")
		s3Endpoint    = flag.String("s3-endpoint", os.Getenv("LAKEHOUSE_S3_ENDPOINT"), "S3 endpoint URL")
		s3KeyFile     = flag.String("s3-access-key-file", os.Getenv("LAKEHOUSE_S3_ACCESS_KEY_FILE"), "File containing S3 access key")
		s3SecFile     = flag.String("s3-secret-key-file", os.Getenv("LAKEHOUSE_S3_SECRET_KEY_FILE"), "File containing S3 secret key")
		bucket        = flag.String("bucket", os.Getenv("LAKEHOUSE_BUCKET"), "S3 bucket for warehouse")
		catalog       = flag.String("catalog", os.Getenv("LAKEHOUSE_CATALOG"), "Catalog/warehouse name")
		pubName       = flag.String("pub-name", os.Getenv("OLAKE_PUBLICATION"), "OLake analytics publication name")
		slotName      = flag.String("slot-name", os.Getenv("OLAKE_SLOT"), "OLake replication slot name")
	)
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	scheme := runtime.NewScheme()
	utilruntime.Must(coordinationv1.AddToScheme(scheme))

	restCfg, err := ctrl.GetConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "loading kubeconfig: %v\n", err)
		os.Exit(1)
	}
	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		fmt.Fprintf(os.Stderr, "creating kubernetes client: %v\n", err)
		os.Exit(1)
	}

	var slotEnsurer lakehouse.SlotEnsurer
	var pgSecret string
	if p := strings.TrimSpace(*analyticsFile); p != "" {
		rawPG, rErr := os.ReadFile(p)
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "reading analytics-pg-url-file: %v\n", rErr)
			os.Exit(1)
		}
		pgSecret = strings.TrimSpace(string(rawPG))
		slotEnsurer = lakehouse.NewPGSlotEnsurer(pgSecret)
	}

	readTrimmed := func(p string) string {
		if strings.TrimSpace(p) == "" {
			return ""
		}
		b, _ := os.ReadFile(p)
		return strings.TrimSpace(string(b))
	}
	cID := readTrimmed(*clientIDFile)
	cSec := readTrimmed(*secretFile)
	s3AK := readTrimmed(*s3KeyFile)
	s3SK := readTrimmed(*s3SecFile)

	var tokProvider lakehouse.TokenProvider
	if *tokenEndpoint != "" && cID != "" && cSec != "" {
		tokProvider = func(ctx context.Context) (string, error) {
			form := url.Values{"grant_type": {"client_credentials"}, "client_id": {cID}, "client_secret": {cSec}}
			req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, *tokenEndpoint, strings.NewReader(form.Encode()))
			if rErr != nil {
				return "", rErr
			}
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			resp, dErr := (&http.Client{Timeout: 10 * time.Second}).Do(req)
			if dErr != nil {
				return "", dErr
			}
			defer resp.Body.Close()
			var out struct {
				AccessToken string `json:"access_token"`
			}
			if decErr := json.NewDecoder(resp.Body).Decode(&out); decErr != nil {
				return "", decErr
			}
			return out.AccessToken, nil
		}
	}

	rec := lakehouse.NewReconciler(lakehouse.Config{
		K8s:           k8sClient,
		Namespace:     *namespace,
		HolderID:      *holderID,
		LakekeeperURL: *lakekeeperURL,
		TokenProvider: tokProvider,
		SlotEnsurer:   slotEnsurer,
		S3Endpoint:    *s3Endpoint,
		S3AccessKey:   s3AK,
		S3SecretKey:   s3SK,
		Bucket:        *bucket,
		CatalogName:   *catalog,
		PubName:       *pubName,
		SlotName:      *slotName,
	})

	res, err := rec.Reconcile(ctx, *holderID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconciliation failed: %v\n", lakehouse.RedactErr(err, cSec, s3SK, pgSecret))
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
}
