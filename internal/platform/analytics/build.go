package analytics

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// BuildBounds are a build's bounds (ADR-123 §6), exactly what _build records.
//
// Watermark and Previous are xid8 values as decimal strings, compared as
// unsigned 64-bit integers; Previous is empty for a model set's first build.
//
// RetentionBoundary is the retention boundary in force for the whole build
// (RFC 3339 UTC): every fact that landed before it has been dropped, and none at
// or after it was dropped. PreviousRetentionBoundary is the previous build's.
// Either is empty when nothing had been dropped. Facts dropped since the
// previous build are exactly those that landed in [Previous…, Retention…).
type BuildBounds struct {
	Watermark                 string
	Previous                  string
	RetentionBoundary         string
	PreviousRetentionBoundary string
}

// DBTRun is what a dbt runner needs for one build.
type DBTRun struct {
	// ProjectDir is a writable copy of the artefact's dbt/ directory.
	ProjectDir string
	// Schema is the next schema the build writes to.
	Schema string
	// SourceSchema holds the bounded views of raw (source `kamarkat`).
	SourceSchema string
	Bounds       BuildBounds
	// Conn addresses the application's analytics database as its dbt role.
	Conn DBTConnection
}

// DBTConnection is the dbt role's connection. Password is read from a 0600 file.
type DBTConnection struct {
	Host         string
	Port         int
	Database     string
	User         string
	PasswordFile string
	// SSLMode is libpq's sslmode: SSLModeDisable on the emulator's loopback,
	// SSLModeRequire on a cluster.
	SSLMode string
}

// DBTRunner runs `dbt build` for one DBTRun and returns a named failure.
type DBTRunner interface {
	Run(ctx context.Context, r DBTRun) error
}

// BuildResult is a completed build.
type BuildResult struct {
	BuildID string
	Bounds  BuildBounds
}

// Build runs one build of a model set (ADR-123 §6): watermark, bounded sources,
// a clone of the current tables, dbt into the next schema, then one swap
// transaction that makes it current and records _build. A failed build leaves
// the current one serving. adminDBURL connects to the application's analytics
// database as a superuser; projectDir is a writable copy of the artefact's dbt/.
func Build(ctx context.Context, adminDBURL string, n Names, digest, projectDir string, conn DBTConnection, runner DBTRunner) (BuildResult, error) {
	serving, err := ServingSchema(digest)
	if err != nil {
		return BuildResult{}, err
	}
	next, _ := NextSchema(digest)
	src, _ := SourceSchema(digest)
	db, err := pgx.Connect(ctx, adminDBURL)
	if err != nil {
		return BuildResult{}, fmt.Errorf("connect to %s: %w", n.Database(), err)
	}
	defer db.Close(context.Background())
	// Held until the build ends (the connection closes): no partition is
	// dropped while it runs, so its retention boundary holds throughout.
	if _, err := db.Exec(ctx, `SELECT pg_advisory_lock($1)`, rawLockKey); err != nil {
		return BuildResult{}, fmt.Errorf("take the build lock: %w", err)
	}

	var b BuildBounds
	if b.RetentionBoundary, err = RetentionBoundary(ctx, db); err != nil {
		return BuildResult{}, fmt.Errorf("read retention boundary: %w", err)
	}
	if err := db.QueryRow(ctx, `SELECT pg_snapshot_xmin(pg_current_snapshot())::text`).Scan(&b.Watermark); err != nil {
		return BuildResult{}, fmt.Errorf("read watermark: %w", err)
	}
	var hasBuild bool
	if err := db.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, serving+"."+BuildTable).Scan(&hasBuild); err != nil {
		return BuildResult{}, err
	}
	if hasBuild {
		var prevRet *string
		if err := db.QueryRow(ctx, fmt.Sprintf(`SELECT watermark::text, %s FROM %s.%s`, retentionText("retention_boundary"), quoteIdent(serving), BuildTable)).Scan(&b.Previous, &prevRet); err != nil {
			return BuildResult{}, fmt.Errorf("read previous bounds: %w", err)
		}
		if prevRet != nil {
			b.PreviousRetentionBoundary = *prevRet
		}
	}

	owner, dbt, cube := quoteIdent(n.RawOwnerRole()), quoteIdent(n.DBTRole()), quoteIdent(n.CubeRole())
	prevBound := "'0'::xid8"
	if b.Previous != "" {
		prevBound = quoteLiteral(b.Previous) + "::xid8"
	}
	cols := `key, content_digest, scope, type, occurred_at, payload, ingested_at, ingested_xid`
	prep := []string{
		"DROP SCHEMA IF EXISTS " + quoteIdent(src) + " CASCADE",
		"DROP SCHEMA IF EXISTS " + quoteIdent(next) + " CASCADE",
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", quoteIdent(src), owner),
		// Views run with their owner's rights, so the dbt role reads raw only
		// through these bounds and never raw.facts itself.
		fmt.Sprintf("CREATE VIEW %s.%s AS SELECT %s FROM raw.facts WHERE ingested_xid < %s::xid8", quoteIdent(src), DBTSourceFacts, cols, quoteLiteral(b.Watermark)),
		fmt.Sprintf("CREATE VIEW %s.%s AS SELECT %s FROM raw.facts WHERE ingested_xid >= %s AND ingested_xid < %s::xid8", quoteIdent(src), DBTSourceFactsSinceLastBuild, cols, prevBound, quoteLiteral(b.Watermark)),
		fmt.Sprintf("ALTER VIEW %s.%s OWNER TO %s", quoteIdent(src), DBTSourceFacts, owner),
		fmt.Sprintf("ALTER VIEW %s.%s OWNER TO %s", quoteIdent(src), DBTSourceFactsSinceLastBuild, owner),
		fmt.Sprintf("GRANT SELECT ON raw.facts TO %s", owner),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", quoteIdent(src), dbt),
		fmt.Sprintf("GRANT SELECT ON %s.%s, %s.%s TO %s", quoteIdent(src), DBTSourceFacts, quoteIdent(src), DBTSourceFactsSinceLastBuild, dbt),
		fmt.Sprintf("CREATE SCHEMA %s AUTHORIZATION %s", quoteIdent(next), dbt),
	}
	for _, s := range prep {
		if _, err := db.Exec(ctx, s); err != nil {
			return BuildResult{}, fmt.Errorf("prepare build (%s): %w", firstLine(s), err)
		}
	}
	if err := cloneTables(ctx, db, serving, next, n.DBTRole()); err != nil {
		return BuildResult{}, err
	}

	runErr := runner.Run(ctx, DBTRun{ProjectDir: projectDir, Schema: next, SourceSchema: src, Bounds: b, Conn: conn})
	if runErr != nil {
		cleanup(db, next, src)
		return BuildResult{}, runErr
	}

	buildID := fmt.Sprintf("%s-%s", time.Now().UTC().Format("20060102T150405Z"), b.Watermark)
	tx, err := db.Begin(ctx)
	if err != nil {
		cleanup(db, next, src)
		return BuildResult{}, err
	}
	old := serving + "_old"
	swap := []string{
		"DROP SCHEMA IF EXISTS " + quoteIdent(old) + " CASCADE",
	}
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1)`, serving).Scan(&exists); err != nil {
		_ = tx.Rollback(ctx)
		cleanup(db, next, src)
		return BuildResult{}, err
	}
	if exists {
		swap = append(swap, fmt.Sprintf("ALTER SCHEMA %s RENAME TO %s", quoteIdent(serving), quoteIdent(old)))
	}
	prev := "NULL"
	if b.Previous != "" {
		prev = quoteLiteral(b.Previous) + "::xid8"
	}
	ts := func(v string) string {
		if v == "" {
			return "NULL"
		}
		return quoteLiteral(v) + "::timestamptz"
	}
	swap = append(swap,
		fmt.Sprintf("ALTER SCHEMA %s RENAME TO %s", quoteIdent(next), quoteIdent(serving)),
		fmt.Sprintf(`CREATE TABLE %s.%s (build_id text NOT NULL, watermark xid8 NOT NULL, previous_watermark xid8,
			retention_boundary timestamptz, previous_retention_boundary timestamptz, finished_at timestamptz NOT NULL)`, quoteIdent(serving), BuildTable),
		fmt.Sprintf(`INSERT INTO %s.%s VALUES (%s, %s::xid8, %s, %s, %s, now())`, quoteIdent(serving), BuildTable, quoteLiteral(buildID), quoteLiteral(b.Watermark), prev,
			ts(b.RetentionBoundary), ts(b.PreviousRetentionBoundary)),
		fmt.Sprintf("ALTER TABLE %s.%s OWNER TO %s", quoteIdent(serving), BuildTable, dbt),
		fmt.Sprintf("GRANT USAGE ON SCHEMA %s TO %s", quoteIdent(serving), cube),
		fmt.Sprintf("GRANT SELECT ON ALL TABLES IN SCHEMA %s TO %s", quoteIdent(serving), cube),
	)
	for _, s := range swap {
		if _, err := tx.Exec(ctx, s); err != nil {
			_ = tx.Rollback(ctx)
			cleanup(db, next, src)
			return BuildResult{}, fmt.Errorf("swap build (%s): %w", firstLine(s), err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		cleanup(db, next, src)
		return BuildResult{}, fmt.Errorf("swap build: %w", err)
	}
	cleanup(db, old, src)
	return BuildResult{BuildID: buildID, Bounds: b}, nil
}

// cloneTables copies the serving schema's tables into the next schema, so
// incremental models start from the current build (ADR-123 §6).
func cloneTables(ctx context.Context, db *pgx.Conn, from, to, owner string) error {
	rows, err := db.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
		WHERE n.nspname=$1 AND c.relkind='r' AND c.relname <> $2 ORDER BY c.relname`, from, BuildTable)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, t)
	}
	rows.Close()
	for _, t := range tables {
		for _, s := range []string{
			fmt.Sprintf("CREATE TABLE %s.%s (LIKE %s.%s INCLUDING ALL)", quoteIdent(to), quoteIdent(t), quoteIdent(from), quoteIdent(t)),
			fmt.Sprintf("INSERT INTO %s.%s SELECT * FROM %s.%s", quoteIdent(to), quoteIdent(t), quoteIdent(from), quoteIdent(t)),
			fmt.Sprintf("ALTER TABLE %s.%s OWNER TO %s", quoteIdent(to), quoteIdent(t), quoteIdent(owner)),
		} {
			if _, err := db.Exec(ctx, s); err != nil {
				return fmt.Errorf("clone %s.%s: %w", from, t, err)
			}
		}
	}
	return nil
}

func cleanup(db *pgx.Conn, schemas ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, s := range schemas {
		_, _ = db.Exec(ctx, "DROP SCHEMA IF EXISTS "+quoteIdent(s)+" CASCADE")
	}
}

// DropModelSet removes a model set's schemas after its builds have stopped
// (ADR-123 §4, the last step before the finalizer is removed). It terminates any
// remaining session of the application's dbt role first, since builds run one
// at a time per application.
func DropModelSet(ctx context.Context, adminDBURL string, n Names, digest string) error {
	serving, err := ServingSchema(digest)
	if err != nil {
		return err
	}
	next, _ := NextSchema(digest)
	src, _ := SourceSchema(digest)
	db, err := pgx.Connect(ctx, adminDBURL)
	if err != nil {
		return err
	}
	defer db.Close(context.Background())
	if _, err := db.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1 AND pid <> pg_backend_pid()`, n.DBTRole()); err != nil {
		return fmt.Errorf("terminate build sessions: %w", err)
	}
	for _, s := range []string{serving, serving + "_old", next, src} {
		if _, err := db.Exec(ctx, "DROP SCHEMA IF EXISTS "+quoteIdent(s)+" CASCADE"); err != nil {
			return fmt.Errorf("drop %s: %w", s, err)
		}
	}
	return nil
}
