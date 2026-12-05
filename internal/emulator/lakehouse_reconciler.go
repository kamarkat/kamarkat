package emulator

import (
	"context"
	"net/http"
	"time"

	plakehouse "github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const lakehouseReconcileLeaseName = plakehouse.LeaseName

// LakehouseReconcileResult aliases the shared ADR-118 §3 platform result.
type LakehouseReconcileResult = plakehouse.Result

// LakehouseReconciler delegates ADR-118 §3 reconciliation directly to the shared
// internal/platform/lakehouse.Reconciler so the emulator and production Jobs
// execute the exact same implementation.
type LakehouseReconciler struct {
	*plakehouse.Reconciler
}

// LakehouseReconcilerConfig provides inputs for the shared platform reconciler
// in emulator contexts.
type LakehouseReconcilerConfig struct {
	K8s           client.Client
	Namespace     string
	Events        *EventLog
	HolderID      string
	LeaseTTL      time.Duration
	LakekeeperURL string
	OIDCServer    *OIDCServer
	CNPG          *LakehouseCNPGManager
	S3Endpoint    string
	S3AccessKey   string
	S3SecretKey   string
	Bucket        string
	CatalogName   string
	PubName       string
	SlotName      string
	Domains       []DataDeclaration
	HTTPClient    *http.Client
}

// NewLakehouseReconciler wraps internal/platform/lakehouse.NewReconciler.
func NewLakehouseReconciler(cfg LakehouseReconcilerConfig) *LakehouseReconciler {
	var tokProvider plakehouse.TokenProvider
	if cfg.OIDCServer != nil {
		oidc := cfg.OIDCServer
		tokProvider = func(_ context.Context) (string, error) {
			return oidc.MintToken(TokenRequest{
				Subject: "lakekeeper-admin",
				Azp:     "lakehouse-reconciler",
				Roles:   []string{"admin", "lakekeeper"},
			})
		}
	}
	var slotEnsurer plakehouse.SlotEnsurer
	if cfg.CNPG != nil {
		slotEnsurer = plakehouse.NewPGSlotEnsurer(cfg.CNPG.AnalyticsDBURL())
	}
	var onEvent func(target, msg string)
	if cfg.Events != nil {
		evLog := cfg.Events
		ns := cfg.Namespace
		onEvent = func(target, msg string) {
			evLog.Record(EventRecord{
				Kind:      "workload",
				Namespace: ns,
				Target:    target,
				Message:   msg,
			})
		}
	}
	rec := plakehouse.NewReconciler(plakehouse.Config{
		K8s:           cfg.K8s,
		Namespace:     cfg.Namespace,
		HolderID:      cfg.HolderID,
		LeaseTTL:      cfg.LeaseTTL,
		LakekeeperURL: cfg.LakekeeperURL,
		TokenProvider: tokProvider,
		SlotEnsurer:   slotEnsurer,
		S3Endpoint:    cfg.S3Endpoint,
		S3AccessKey:   cfg.S3AccessKey,
		S3SecretKey:   cfg.S3SecretKey,
		Bucket:        cfg.Bucket,
		CatalogName:   cfg.CatalogName,
		PubName:       cfg.PubName,
		SlotName:      cfg.SlotName,
		Domains:       cfg.Domains,
		HTTPClient:    cfg.HTTPClient,
		OnEvent:       onEvent,
	})
	return &LakehouseReconciler{Reconciler: rec}
}

// RedactSecrets delegates to internal/platform/lakehouse.RedactSecrets.
func RedactSecrets(msg string, extraSecrets ...string) string {
	return plakehouse.RedactSecrets(msg, extraSecrets...)
}

// RedactErr delegates to internal/platform/lakehouse.RedactErr.
func RedactErr(err error, extraSecrets ...string) error {
	return plakehouse.RedactErr(err, extraSecrets...)
}
