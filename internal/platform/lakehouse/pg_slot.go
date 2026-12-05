package lakehouse

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
)

// SlotEnsurer owns OLake's logical replication slot (`pgoutput`) and analytics
// projection publication (ADR-118 §3 / §5). Both the emulator and production
// reconciliation Jobs use PGSlotEnsurer against the analytics PostgreSQL DB.
type SlotEnsurer interface {
	EnsureOLakeSlotAndPublication(ctx context.Context, pubName, slotName string, tables []string) (slotRecreated bool, err error)
}

// PGSlotEnsurer ensures OLake's analytics publication and pgoutput logical
// replication slot directly on a PostgreSQL 18 analytics database.
type PGSlotEnsurer struct {
	AnalyticsDBURL string
}

// NewPGSlotEnsurer constructs a slot ensurer targeting analyticsDBURL.
func NewPGSlotEnsurer(analyticsDBURL string) *PGSlotEnsurer {
	return &PGSlotEnsurer{AnalyticsDBURL: analyticsDBURL}
}

// EnsureOLakeSlotAndPublication creates the analytics projection publication
// (insert/update/delete only, never truncate) and logical replication slot
// (`pgoutput`), recreating the slot if invalidated by max_slot_wal_keep_size.
func (p *PGSlotEnsurer) EnsureOLakeSlotAndPublication(ctx context.Context, pubName, slotName string, tables []string) (slotRecreated bool, err error) {
	conn, err := pgx.Connect(ctx, p.AnalyticsDBURL)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)

	// 1. Ensure publication exists (insert, update, delete only; no truncate).
	var existingTables []string
	for _, t := range tables {
		var reg *string
		if qErr := conn.QueryRow(ctx, "SELECT to_regclass($1)::text", t).Scan(&reg); qErr == nil && reg != nil && *reg != "" {
			existingTables = append(existingTables, t)
		}
	}
	var pubExists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_publication WHERE pubname = $1)", pubName).Scan(&pubExists); err != nil {
		return false, err
	}
	if !pubExists {
		var pubSQL string
		switch {
		case len(tables) == 0:
			pubSQL = fmt.Sprintf("CREATE PUBLICATION %s FOR ALL TABLES WITH (publish = 'insert, update, delete')", QuotePGIdent(pubName))
		case len(existingTables) > 0:
			quoted := make([]string, 0, len(existingTables))
			for _, t := range existingTables {
				quoted = append(quoted, QuotePGQualifiedTable(t))
			}
			pubSQL = fmt.Sprintf(
				"CREATE PUBLICATION %s FOR TABLE %s WITH (publish = 'insert, update, delete', publish_via_partition_root = true)",
				QuotePGIdent(pubName), strings.Join(quoted, ", "),
			)
		default:
			pubSQL = fmt.Sprintf(
				"CREATE PUBLICATION %s WITH (publish = 'insert, update, delete', publish_via_partition_root = true)",
				QuotePGIdent(pubName),
			)
		}
		if _, err := conn.Exec(ctx, pubSQL); err != nil {
			return false, err
		}
	} else if len(existingTables) > 0 {
		for _, t := range existingTables {
			var inPub bool
			if qErr := conn.QueryRow(ctx,
				"SELECT EXISTS(SELECT 1 FROM pg_publication_tables WHERE pubname = $1 AND (schemaname || '.' || tablename = $2 OR (schemaname = 'public' AND tablename = $2)))",
				pubName, strings.TrimPrefix(t, "public."),
			).Scan(&inPub); qErr == nil && !inPub {
				_, _ = conn.Exec(ctx, fmt.Sprintf("ALTER PUBLICATION %s ADD TABLE %s", QuotePGIdent(pubName), QuotePGQualifiedTable(t)))
			}
		}
	}

	// 2. Check logical slot and detect WAL invalidation (ADR-118 §5).
	var exists bool
	var invalidReason *string
	err = conn.QueryRow(ctx, "SELECT true, invalidation_reason FROM pg_replication_slots WHERE slot_name = $1", slotName).Scan(&exists, &invalidReason)
	if err != nil && err != pgx.ErrNoRows {
		var simple bool
		if sErr := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_replication_slots WHERE slot_name = $1)", slotName).Scan(&simple); sErr != nil {
			return false, err
		}
		exists = simple
	}
	if exists && invalidReason != nil && *invalidReason != "" {
		if _, dErr := conn.Exec(ctx, "SELECT pg_drop_replication_slot($1)", slotName); dErr != nil {
			return false, fmt.Errorf("dropping invalidated OLake slot %s (%s): %w", slotName, *invalidReason, dErr)
		}
		exists = false
		slotRecreated = true
	}
	if !exists {
		if _, err := conn.Exec(ctx, "SELECT pg_create_logical_replication_slot($1, 'pgoutput')", slotName); err != nil {
			return false, fmt.Errorf("creating OLake slot %s: %w", slotName, err)
		}
		return true, nil
	}
	return slotRecreated, nil
}

var nonPGIdentRe = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// SanitizePGIdent converts a name into a valid lowercase PostgreSQL identifier.
func SanitizePGIdent(s string) string {
	cleaned := strings.ToLower(nonPGIdentRe.ReplaceAllString(strings.TrimSpace(s), "_"))
	cleaned = strings.Trim(cleaned, "_")
	if cleaned == "" {
		return "emu"
	}
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
	}
	return cleaned
}

// QuotePGIdent safely double-quotes a PostgreSQL identifier.
func QuotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// QuotePGLiteral safely single-quotes a PostgreSQL string literal.
func QuotePGLiteral(val string) string {
	return "'" + strings.ReplaceAll(val, "'", "''") + "'"
}

// QuotePGQualifiedTable quotes schema.table safely (defaulting schema to public).
func QuotePGQualifiedTable(t string) string {
	if s, tbl, ok := strings.Cut(t, "."); ok {
		return QuotePGIdent(strings.TrimSpace(s)) + "." + QuotePGIdent(strings.TrimSpace(tbl))
	}
	return QuotePGIdent("public") + "." + QuotePGIdent(strings.TrimSpace(t))
}
