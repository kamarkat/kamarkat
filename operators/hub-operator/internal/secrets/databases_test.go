package secrets

import (
	"context"
	"strings"
	"testing"
)

func TestPerDatabasePasswordsZeroOneTwoAndMissingError(t *testing.T) {
	ctx := context.Background()

	// 1. Zero databases -> no database password written, DBOutcome == EnsureSkipped.
	s0, srv0 := storeWith(t, nil, nil)
	res0, err := s0.EnsureTenantFolderAndCredentials(ctx, "c1", "acme", "shop", nil, nil, false, true, false, false)
	if err != nil {
		t.Fatalf("0 databases failed: %v", err)
	}
	if res0.DBOutcome != EnsureSkipped || len(res0.SeededDatabases) != 0 {
		t.Fatalf("0 databases: DBOutcome=%v Seeded=%v; want EnsureSkipped, []", res0.DBOutcome, res0.SeededDatabases)
	}
	for k := range srv0.kv[tenantScope] {
		if strings.HasSuffix(k, "-db-password") || k == "db-password" {
			t.Fatalf("0 databases wrote unexpected db key %q", k)
		}
	}

	// 2. Two databases [main, authz] -> both get distinct <key>-db-password fields.
	s2, srv2 := storeWith(t, nil, nil)
	res2, err := s2.EnsureTenantFolderAndCredentials(ctx, "c1", "acme", "shop", []TenantDatabaseSpec{
		{Key: "main"},
		{Key: "authz"},
	}, nil, false, true, false, false)
	if err != nil {
		t.Fatalf("2 databases failed: %v", err)
	}
	if res2.DBOutcome != EnsureCreated || len(res2.SeededDatabases) != 2 {
		t.Fatalf("2 databases: DBOutcome=%v Seeded=%v", res2.DBOutcome, res2.SeededDatabases)
	}
	for _, key := range []string{"main-db-password", "authz-db-password"} {
		if v, ok := srv2.kv[tenantScope][key]; !ok || v == "" {
			t.Fatalf("expected %s in OpenBao scope, got %v", key, srv2.kv[tenantScope])
		}
	}
	if _, ok := srv2.kv[tenantScope]["db-password"]; ok {
		t.Fatal("legacy db-password field must not be written")
	}

	// 3. Previously provisioned database missing its password -> hard error naming key.
	sMissing, _ := storeWith(t, map[string]any{
		"main-db-password": "present",
		CachePasswordKey:   "c",
		internalKey:        "t",
	}, nil)
	resMissing, err := sMissing.EnsureTenantFolderAndCredentials(ctx, "c1", "acme", "shop", []TenantDatabaseSpec{
		{Key: "main", PreviouslyProvisioned: true},
		{Key: "authz", PreviouslyProvisioned: true},
	}, nil, false, false, false, false)
	if err == nil || !strings.Contains(err.Error(), "authz-db-password") {
		t.Fatalf("expected error naming authz-db-password, got %v", err)
	}
	if resMissing == nil || resMissing.Result != EnsureMissing || resMissing.DBOutcome != EnsureMissing {
		t.Fatalf("expected EnsureMissing, got %+v", resMissing)
	}

	// 4. Adding a brand-new 2nd key later when main is already provisioned generates only the new key.
	sAdd, srvAdd := storeWith(t, map[string]any{
		"main-db-password": "keep-existing-main",
		CachePasswordKey:   "c",
		internalKey:        "t",
	}, nil)
	resAdd, err := sAdd.EnsureTenantFolderAndCredentials(ctx, "c1", "acme", "shop", []TenantDatabaseSpec{
		{Key: "main", PreviouslyProvisioned: true},
		{Key: "authz", PreviouslyProvisioned: false},
	}, nil, false, false, false, false)
	if err != nil {
		t.Fatalf("adding 2nd database failed: %v", err)
	}
	if resAdd.DBOutcome != EnsureCreated || srvAdd.kv[tenantScope]["main-db-password"] != "keep-existing-main" || srvAdd.kv[tenantScope]["authz-db-password"] == "" {
		t.Fatalf("unexpected state after adding 2nd db: res=%+v kv=%v", resAdd, srvAdd.kv[tenantScope])
	}
}
