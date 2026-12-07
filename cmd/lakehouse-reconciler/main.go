package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/slot"
)

// Command entrypoint executed by production Kubernetes OLake slot reconciliation Jobs
// (ADR-118 §3 / §5) using internal/platform/lakehouse/slot.
func main() {
	var (
		namespace     = flag.String("namespace", os.Getenv("POD_NAMESPACE"), "Kubernetes namespace holding the reconciler Lease")
		holderID      = flag.String("holder", os.Getenv("HOSTNAME"), "Lease holder identity")
		_             = flag.String("lakekeeper-url", os.Getenv("LAKEKEEPER_URL"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("token-endpoint", os.Getenv("OIDC_TOKEN_ENDPOINT"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("client-id-file", os.Getenv("OIDC_CLIENT_ID_FILE"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("client-secret-file", os.Getenv("OIDC_CLIENT_SECRET_FILE"), "Deprecated: catalog reconciliation runs in hub-operator")
		analyticsFile = flag.String("analytics-pg-url-file", os.Getenv("ANALYTICS_PG_URL_FILE"), "File containing analytics PostgreSQL URL")
		_             = flag.String("s3-endpoint", os.Getenv("LAKEHOUSE_S3_ENDPOINT"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("s3-access-key-file", os.Getenv("LAKEHOUSE_S3_ACCESS_KEY_FILE"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("s3-secret-key-file", os.Getenv("LAKEHOUSE_S3_SECRET_KEY_FILE"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("bucket", os.Getenv("LAKEHOUSE_BUCKET"), "Deprecated: catalog reconciliation runs in hub-operator")
		_             = flag.String("catalog", os.Getenv("LAKEHOUSE_CATALOG"), "Deprecated: catalog reconciliation runs in hub-operator")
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

	var slotEnsurer slot.SlotEnsurer
	var pgSecret string
	if p := strings.TrimSpace(*analyticsFile); p != "" {
		rawPG, rErr := os.ReadFile(p)
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "reading analytics-pg-url-file: %v\n", rErr)
			os.Exit(1)
		}
		pgSecret = strings.TrimSpace(string(rawPG))
		slotEnsurer = slot.NewPGSlotEnsurer(pgSecret)
	}

	rec, err := slot.New(slot.Config{
		K8s:          k8sClient,
		Namespace:    *namespace,
		HolderID:     *holderID,
		SlotEnsurer:  slotEnsurer,
		PubName:      *pubName,
		SlotName:     *slotName,
		ExtraSecrets: []string{pgSecret},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuring slot reconciler: %v\n", lakehouse.RedactErr(err, pgSecret))
		os.Exit(1)
	}

	res, err := rec.Reconcile(ctx, *holderID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "reconciliation failed: %v\n", lakehouse.RedactErr(err, pgSecret))
		os.Exit(1)
	}
	out, _ := json.MarshalIndent(res, "", "  ")
	fmt.Println(string(out))
}
