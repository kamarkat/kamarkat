package emulator

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	plakeslot "github.com/kamarkat/kamarkat/internal/platform/lakehouse/slot"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

var (
	cnpgPublicationGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Publication"}
	cnpgSubscriptionGVK = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Subscription"}
)

const cnpgFinalizer = "kakt-emu.postgresql.cnpg.io/finalizer"

// LakehouseCNPGManager manages per-instance PostgreSQL 18 source and analytics
// databases plus CNPG Publication/Subscription logical replication controllers
// and the OLake logical slot.
type LakehouseCNPGManager struct {
	mu               sync.Mutex
	k8s              client.Client
	events           *EventLog
	instanceID       string
	sourceAdminURL   string
	analyticsAdminURL string
	sourceDBName            string
	analyticsDBName         string
	lakekeeperDBName        string
	lakekeeperOpenFGADBName string
	sourceDBURL             string
	analyticsDBURL          string
	lakekeeperDBURL         string
	lakekeeperOpenFGADBURL  string
	sourceConnInfo          string
}

// NewLakehouseCNPGManager creates isolated source, analytics, Lakekeeper, and
// Lakekeeper OpenFGA databases scoped to instanceID inside the two PG 18 servers.
func NewLakehouseCNPGManager(ctx context.Context, k8s client.Client, events *EventLog, instanceID, srcURL, anaURL string) (*LakehouseCNPGManager, error) {
	safeID := sanitizePGIdent("lh_" + strings.ToLower(instanceID))
	mgr := &LakehouseCNPGManager{
		k8s:                     k8s,
		events:                  events,
		instanceID:              instanceID,
		sourceAdminURL:          srcURL,
		analyticsAdminURL:       anaURL,
		sourceDBName:            safeID + "_src",
		analyticsDBName:         safeID + "_ana",
		lakekeeperDBName:        safeID + "_lk",
		lakekeeperOpenFGADBName: safeID + "_fga",
	}
	if err := mgr.provisionDatabases(ctx); err != nil {
		return nil, err
	}
	return mgr, nil
}

// SourceDBURL returns the connection URL to the isolated per-instance source database.
func (m *LakehouseCNPGManager) SourceDBURL() string { return m.sourceDBURL }

// AnalyticsDBURL returns the connection URL to the isolated per-instance analytics projection database.
func (m *LakehouseCNPGManager) AnalyticsDBURL() string { return m.analyticsDBURL }

// LakekeeperDBURL returns the connection URL to the isolated per-instance Lakekeeper metadata database.
func (m *LakehouseCNPGManager) LakekeeperDBURL() string { return m.lakekeeperDBURL }

// LakekeeperOpenFGADBURL returns the connection URL to Lakekeeper's isolated OpenFGA Postgres database.
func (m *LakehouseCNPGManager) LakekeeperOpenFGADBURL() string { return m.lakekeeperOpenFGADBURL }

// SourceDBName returns the isolated source database name.
func (m *LakehouseCNPGManager) SourceDBName() string { return m.sourceDBName }

// AnalyticsDBName returns the isolated analytics database name.
func (m *LakehouseCNPGManager) AnalyticsDBName() string { return m.analyticsDBName }

func (m *LakehouseCNPGManager) provisionDatabases(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var err error
	m.sourceDBURL, err = replacePGDatabase(m.sourceAdminURL, m.sourceDBName)
	if err != nil {
		return fmt.Errorf("invalid sourcePostgresUrl: %w", err)
	}
	m.analyticsDBURL, err = replacePGDatabase(m.analyticsAdminURL, m.analyticsDBName)
	if err != nil {
		return fmt.Errorf("invalid analyticsPostgresUrl: %w", err)
	}
	m.lakekeeperDBURL, err = replacePGDatabase(m.analyticsAdminURL, m.lakekeeperDBName)
	if err != nil {
		return fmt.Errorf("invalid analyticsPostgresUrl for lakekeeper: %w", err)
	}
	m.lakekeeperOpenFGADBURL, err = replacePGDatabase(m.analyticsAdminURL, m.lakekeeperOpenFGADBName)
	if err != nil {
		return fmt.Errorf("invalid analyticsPostgresUrl for lakekeeper openfga: %w", err)
	}
	m.sourceConnInfo, err = pgConnStringForSubscription(m.sourceDBURL)
	if err != nil {
		return fmt.Errorf("building subscription conninfo: %w", err)
	}

	if err := recreatePGDatabase(ctx, m.sourceAdminURL, m.sourceDBName); err != nil {
		return fmt.Errorf("creating isolated source DB %s: %w", m.sourceDBName, err)
	}
	if err := recreatePGDatabase(ctx, m.analyticsAdminURL, m.analyticsDBName); err != nil {
		return fmt.Errorf("creating isolated analytics DB %s: %w", m.analyticsDBName, err)
	}
	if err := recreatePGDatabase(ctx, m.analyticsAdminURL, m.lakekeeperDBName); err != nil {
		return fmt.Errorf("creating isolated lakekeeper DB %s: %w", m.lakekeeperDBName, err)
	}
	if err := recreatePGDatabase(ctx, m.analyticsAdminURL, m.lakekeeperOpenFGADBName); err != nil {
		return fmt.Errorf("creating isolated lakekeeper OpenFGA DB %s: %w", m.lakekeeperOpenFGADBName, err)
	}
	return nil
}

// Reset tears down active replication objects and recreates clean per-instance databases.
func (m *LakehouseCNPGManager) Reset(ctx context.Context) error {
	_ = m.CleanupReplication(ctx)
	return m.provisionDatabases(ctx)
}

// Teardown drops subscriptions, publications/slots on this instance's DBs, and drops all per-instance DBs
// including Lakekeeper and Lakekeeper's OpenFGA Postgres database.
func (m *LakehouseCNPGManager) Teardown(ctx context.Context) error {
	_ = m.CleanupReplication(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	dropErr1 := dropPGDatabase(ctx, m.analyticsAdminURL, m.analyticsDBName)
	dropErr2 := dropPGDatabase(ctx, m.sourceAdminURL, m.sourceDBName)
	dropErr3 := dropPGDatabase(ctx, m.analyticsAdminURL, m.lakekeeperDBName)
	dropErr4 := dropPGDatabase(ctx, m.analyticsAdminURL, m.lakekeeperOpenFGADBName)
	for _, err := range []error{dropErr1, dropErr2, dropErr3, dropErr4} {
		if err != nil {
			return err
		}
	}
	return nil
}

// CleanupReplication disables/drops all subscriptions on analyticsDB and slots/publications on sourceDB.
func (m *LakehouseCNPGManager) CleanupReplication(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if aConn, err := pgx.Connect(cctx, m.analyticsDBURL); err == nil {
		rows, rErr := aConn.Query(cctx, "SELECT subname FROM pg_subscription s JOIN pg_database d ON s.subdbid = d.oid WHERE d.datname = current_database()")
		if rErr == nil {
			var subs []string
			for rows.Next() {
				var name string
				if rows.Scan(&name) == nil {
					subs = append(subs, name)
				}
			}
			rows.Close()
			for _, sub := range subs {
				q := quotePGIdent(sub)
				_, _ = aConn.Exec(cctx, "ALTER SUBSCRIPTION "+q+" DISABLE")
				_, _ = aConn.Exec(cctx, "ALTER SUBSCRIPTION "+q+" SET (slot_name = NONE)")
				_, _ = aConn.Exec(cctx, "DROP SUBSCRIPTION IF EXISTS "+q)
			}
		}
		_, _ = aConn.Exec(cctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE database = current_database()")
		_ = aConn.Close(cctx)
	}

	if sConn, err := pgx.Connect(cctx, m.sourceDBURL); err == nil {
		_, _ = sConn.Exec(cctx, "SELECT pg_drop_replication_slot(slot_name) FROM pg_replication_slots WHERE database = current_database()")
		_ = sConn.Close(cctx)
	}
	return nil
}

// SetupWithManager registers the Publication and Subscription controllers with mgr.
func (m *LakehouseCNPGManager) SetupWithManager(mgr ctrl.Manager) error {
	pubObj := &unstructured.Unstructured{}
	pubObj.SetGroupVersionKind(cnpgPublicationGVK)
	if err := ctrl.NewControllerManagedBy(mgr).
		For(pubObj).
		Named("kakt-emu-cnpg-publication").
		Complete(&cnpgPublicationReconciler{mgr: m}); err != nil {
		return fmt.Errorf("registering Publication controller: %w", err)
	}

	subObj := &unstructured.Unstructured{}
	subObj.SetGroupVersionKind(cnpgSubscriptionGVK)
	if err := ctrl.NewControllerManagedBy(mgr).
		For(subObj).
		Named("kakt-emu-cnpg-subscription").
		Complete(&cnpgSubscriptionReconciler{mgr: m}); err != nil {
		return fmt.Errorf("registering Subscription controller: %w", err)
	}
	return nil
}

type cnpgPublicationReconciler struct {
	mgr *LakehouseCNPGManager
}

func (r *cnpgPublicationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(cnpgPublicationGVK)
	if err := r.mgr.k8s.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	pubName, _, _ := unstructured.NestedString(obj.Object, "spec", "name")
	if pubName == "" {
		pubName = sanitizePGIdent(obj.GetName())
	}
	reclaim, _, _ := unstructured.NestedString(obj.Object, "spec", "publicationReclaimPolicy")

	if !obj.GetDeletionTimestamp().IsZero() {
		if reclaim == "" || strings.EqualFold(reclaim, "delete") {
			if conn, err := pgx.Connect(ctx, r.mgr.sourceDBURL); err == nil {
				_, _ = conn.Exec(ctx, "DROP PUBLICATION IF EXISTS "+quotePGIdent(pubName))
				_ = conn.Close(ctx)
			}
		}
		if controllerutil.ContainsFinalizer(obj, cnpgFinalizer) {
			controllerutil.RemoveFinalizer(obj, cnpgFinalizer)
			_ = r.mgr.k8s.Update(ctx, obj)
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(obj, cnpgFinalizer) {
		controllerutil.AddFinalizer(obj, cnpgFinalizer)
		if err := r.mgr.k8s.Update(ctx, obj); err != nil {
			return ctrl.Result{}, err
		}
	}

	sqlStmt, err := buildCreatePublicationSQL(pubName, obj.Object)
	if err != nil {
		_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Failed", err.Error())
		return ctrl.Result{}, err
	}

	conn, err := pgx.Connect(ctx, r.mgr.sourceDBURL)
	if err != nil {
		_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Pending", RedactSecrets(err.Error()))
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	defer conn.Close(ctx)

	var exists bool
	if qErr := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_publication WHERE pubname = $1)", pubName).Scan(&exists); qErr != nil {
		return ctrl.Result{}, qErr
	}
	if exists {
		_, _ = conn.Exec(ctx, "DROP PUBLICATION IF EXISTS "+quotePGIdent(pubName))
	}
	if _, err := conn.Exec(ctx, sqlStmt); err != nil {
		_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Failed", RedactSecrets(err.Error()))
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Ready", fmt.Sprintf("Publication %s active (insert/update/delete, no truncate)", pubName))
	if r.mgr.events != nil {
		r.mgr.events.Record(EventRecord{Kind: "workload", Namespace: obj.GetNamespace(), Target: "publication/" + pubName, Message: "CNPG Publication reconciled"})
	}
	return ctrl.Result{}, nil
}

type cnpgSubscriptionReconciler struct {
	mgr *LakehouseCNPGManager
}

func (r *cnpgSubscriptionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(cnpgSubscriptionGVK)
	if err := r.mgr.k8s.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	subName, _, _ := unstructured.NestedString(obj.Object, "spec", "name")
	if subName == "" {
		subName = sanitizePGIdent(obj.GetName())
	}
	pubName, _, _ := unstructured.NestedString(obj.Object, "spec", "publicationName")
	if pubName == "" {
		return ctrl.Result{}, fmt.Errorf("subscription %s missing spec.publicationName", req.NamespacedName)
	}
	reclaim, _, _ := unstructured.NestedString(obj.Object, "spec", "subscriptionReclaimPolicy")
	slotName := sanitizePGIdent(r.mgr.instanceID + "_" + subName + "_slot")

	if !obj.GetDeletionTimestamp().IsZero() {
		if reclaim == "" || strings.EqualFold(reclaim, "delete") {
			if aConn, err := pgx.Connect(ctx, r.mgr.analyticsDBURL); err == nil {
				q := quotePGIdent(subName)
				_, _ = aConn.Exec(ctx, "ALTER SUBSCRIPTION "+q+" DISABLE")
				_, _ = aConn.Exec(ctx, "ALTER SUBSCRIPTION "+q+" SET (slot_name = NONE)")
				_, _ = aConn.Exec(ctx, "DROP SUBSCRIPTION IF EXISTS "+q)
				_ = aConn.Close(ctx)
			}
			if sConn, err := pgx.Connect(ctx, r.mgr.sourceDBURL); err == nil {
				_, _ = sConn.Exec(ctx, "SELECT pg_drop_replication_slot($1) FROM pg_replication_slots WHERE slot_name = $1", slotName)
				_ = sConn.Close(ctx)
			}
		}
		if controllerutil.ContainsFinalizer(obj, cnpgFinalizer) {
			controllerutil.RemoveFinalizer(obj, cnpgFinalizer)
			_ = r.mgr.k8s.Update(ctx, obj)
		}
		return ctrl.Result{}, nil
	}

	if !controllerutil.ContainsFinalizer(obj, cnpgFinalizer) {
		controllerutil.AddFinalizer(obj, cnpgFinalizer)
		if err := r.mgr.k8s.Update(ctx, obj); err != nil {
			return ctrl.Result{}, err
		}
	}

	aConn, err := pgx.Connect(ctx, r.mgr.analyticsDBURL)
	if err != nil {
		_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Pending", RedactSecrets(err.Error()))
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}
	defer aConn.Close(ctx)

	var exists bool
	if err := aConn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_subscription s JOIN pg_database d ON s.subdbid = d.oid WHERE d.datname = current_database() AND s.subname = $1)", subName).Scan(&exists); err != nil {
		return ctrl.Result{}, err
	}
	if !exists {
		sqlStmt := fmt.Sprintf(
			"CREATE SUBSCRIPTION %s CONNECTION %s PUBLICATION %s WITH (slot_name = %s, create_slot = true, copy_data = true)",
			quotePGIdent(subName),
			quotePGLiteral(r.mgr.sourceConnInfo),
			quotePGIdent(pubName),
			quotePGLiteral(slotName),
		)
		if _, err := aConn.Exec(ctx, sqlStmt); err != nil {
			_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Failed", RedactSecrets(err.Error()))
			return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
		}
	}
	_ = setCNPGStatus(ctx, r.mgr.k8s, obj, "Ready", fmt.Sprintf("Subscription %s streaming publication %s", subName, pubName))
	if r.mgr.events != nil {
		r.mgr.events.Record(EventRecord{Kind: "workload", Namespace: obj.GetNamespace(), Target: "subscription/" + subName, Message: "CNPG Subscription reconciled"})
	}
	return ctrl.Result{}, nil
}

// EnsureOLakeSlotAndPublication delegates to the shared platform PGSlotEnsurer.
func (m *LakehouseCNPGManager) EnsureOLakeSlotAndPublication(ctx context.Context, pubName, slotName string, tables []string) (slotRecreated bool, err error) {
	return plakeslot.NewPGSlotEnsurer(m.analyticsDBURL).EnsureOLakeSlotAndPublication(ctx, pubName, slotName, tables)
}

// VerifyOLakeSlotAndPublication enforces OLake's start-up invariant: OLake
// checks that both its slot and publication exist and refuses to start otherwise.
func (m *LakehouseCNPGManager) VerifyOLakeSlotAndPublication(ctx context.Context, pubName, slotName string) error {
	conn, err := pgx.Connect(ctx, m.analyticsDBURL)
	if err != nil {
		return fmt.Errorf("connecting to analytics PG to verify OLake prerequisites: %w", err)
	}
	defer conn.Close(ctx)

	var pubOK, slotOK bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_publication WHERE pubname = $1)", pubName).Scan(&pubOK); err != nil {
		return err
	}
	if !pubOK {
		return fmt.Errorf("OLake startup refused: publication %q does not exist on analytics database (owned by §3 reconciliation)", pubName)
	}
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_replication_slots WHERE slot_name = $1 AND plugin = 'pgoutput' AND (invalidation_reason IS NULL OR invalidation_reason = ''))", slotName).Scan(&slotOK); err != nil {
		return err
	}
	if !slotOK {
		return fmt.Errorf("OLake startup refused: valid logical replication slot %q (pgoutput) does not exist on analytics database", slotName)
	}
	return nil
}

func buildCreatePublicationSQL(pubName string, cr map[string]any) (string, error) {
	objs, found, _ := unstructured.NestedSlice(cr, "spec", "target", "objects")
	if !found || len(objs) == 0 {
		return fmt.Sprintf("CREATE PUBLICATION %s FOR ALL TABLES WITH (publish = 'insert, update, delete', publish_via_partition_root = true)", quotePGIdent(pubName)), nil
	}
	var tableClauses []string
	for _, item := range objs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		tblMap, ok := m["table"].(map[string]any)
		if !ok {
			continue
		}
		name, _ := tblMap["name"].(string)
		schema, _ := tblMap["schema"].(string)
		if name == "" {
			continue
		}
		if schema == "" {
			schema = "public"
		}
		clause := quotePGIdent(schema) + "." + quotePGIdent(name)
		if rawCols, ok := tblMap["columns"].([]any); ok && len(rawCols) > 0 {
			cols := make([]string, 0, len(rawCols))
			for _, c := range rawCols {
				if cs, ok := c.(string); ok && cs != "" {
					cols = append(cols, quotePGIdent(cs))
				}
			}
			if len(cols) > 0 {
				clause += " (" + strings.Join(cols, ", ") + ")"
			}
		}
		tableClauses = append(tableClauses, clause)
	}
	if len(tableClauses) == 0 {
		return "", fmt.Errorf("publication %s spec.target.objects contains no tables", pubName)
	}
	return fmt.Sprintf("CREATE PUBLICATION %s FOR TABLE %s WITH (publish = 'insert, update, delete', publish_via_partition_root = true)",
		quotePGIdent(pubName), strings.Join(tableClauses, ", ")), nil
}

func setCNPGStatus(ctx context.Context, k8s client.Client, obj *unstructured.Unstructured, phase, msg string) error {
	_ = unstructured.SetNestedField(obj.Object, phase == "Ready", "status", "applied")
	_ = unstructured.SetNestedField(obj.Object, msg, "status", "message")
	_ = unstructured.SetNestedField(obj.Object, obj.GetGeneration(), "status", "observedGeneration")
	return k8s.Status().Update(ctx, obj)
}

func recreatePGDatabase(ctx context.Context, adminURL, dbName string) error {
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, _ = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+quotePGIdent(dbName)+" WITH (FORCE)")
	_, err = conn.Exec(ctx, "CREATE DATABASE "+quotePGIdent(dbName))
	return err
}

func dropPGDatabase(ctx context.Context, adminURL, dbName string) error {
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "DROP DATABASE IF EXISTS "+quotePGIdent(dbName)+" WITH (FORCE)")
	return err
}

func replacePGDatabase(rawURL, dbName string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Path = "/" + dbName
	return u.String(), nil
}

func pgConnStringForSubscription(rawURL string) (string, error) {
	cfg, err := pgconn.ParseConfig(rawURL)
	if err != nil {
		return "", err
	}
	parts := []string{
		fmt.Sprintf("host=%s", cfg.Host),
		fmt.Sprintf("port=%d", cfg.Port),
		fmt.Sprintf("dbname=%s", cfg.Database),
		fmt.Sprintf("user=%s", cfg.User),
	}
	if cfg.Password != "" {
		parts = append(parts, fmt.Sprintf("password=%s", cfg.Password))
	}
	return strings.Join(parts, " "), nil
}

var nonIdentRe = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

func sanitizePGIdent(s string) string {
	cleaned := strings.ToLower(nonIdentRe.ReplaceAllString(strings.TrimSpace(s), "_"))
	cleaned = strings.Trim(cleaned, "_")
	if cleaned == "" {
		return "emu"
	}
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
	}
	return cleaned
}

func quotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quotePGLiteral(val string) string {
	return "'" + strings.ReplaceAll(val, "'", "''") + "'"
}
