package emulator

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPostgresDefaultsToUTCWhenHostTimezoneIsNonUTC(t *testing.T) {
	t.Setenv("TZ", "Asia/Kolkata")

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg := DefaultConfig()
	cfg.Name = "pg-utc-test"
	cfg.Databases = []DatabaseDecl{{Key: "main"}, {Key: "analytics"}}
	if _, err := ResolveCachedPostgresDir(cfg); err != nil {
		t.Skipf("postgres runtime not cached: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	checkConnUTC := func(label, dsn string) {
		t.Helper()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatalf("%s connect: %v", label, err)
		}
		defer conn.Close(ctx)

		var tz string
		if err := conn.QueryRow(ctx, "SHOW TIMEZONE").Scan(&tz); err != nil {
			t.Fatalf("%s SHOW TIMEZONE: %v", label, err)
		}
		if tz != "UTC" {
			t.Fatalf("%s timezone = %q, want %q", label, tz, "UTC")
		}

		var nowText string
		var nowPG time.Time
		if err := conn.QueryRow(ctx, "SELECT now()::text, now()").Scan(&nowText, &nowPG); err != nil {
			t.Fatalf("%s SELECT now(): %v", label, err)
		}
		if !strings.HasSuffix(nowText, "+00") {
			t.Fatalf("%s now()::text = %q, expected +00 UTC offset", label, nowText)
		}
		if diff := time.Since(nowPG.UTC()); diff < -10*time.Second || diff > 10*time.Second {
			t.Fatalf("%s now() = %v differs from host UTC %v by %v", label, nowPG.UTC(), time.Now().UTC(), diff)
		}
	}

	sup1, err := StartPostgresSupervisorWithPort(ctx, cfg, stateDir, "", 0, map[int]bool{})
	if err != nil {
		t.Fatalf("first StartPostgresSupervisorWithPort: %v", err)
	}
	checkConnUTC("boot1/admin", sup1.AdminURL)
	checkConnUTC("boot1/main", sup1.DatabaseURLs["main"])
	checkConnUTC("boot1/analytics", sup1.DatabaseURLs["analytics"])
	port := sup1.Port
	sup1.Stop()

	// Resume from retained PGDATA with non-UTC host TZ; timezone must remain UTC.
	sup2, err := StartPostgresSupervisorWithPort(ctx, cfg, stateDir, "", port, map[int]bool{})
	if err != nil {
		t.Fatalf("resume StartPostgresSupervisorWithPort: %v", err)
	}
	defer sup2.Stop()
	checkConnUTC("boot2/admin", sup2.AdminURL)
	checkConnUTC("boot2/main", sup2.DatabaseURLs["main"])
	checkConnUTC("boot2/analytics", sup2.DatabaseURLs["analytics"])
}
