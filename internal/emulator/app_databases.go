package emulator

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
)

// subAppKey is a tenant sub-application's database key: lowercase letters, digits and hyphens (ADR-120 §1).
var subAppKey = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// handleAppDatabase gives a tenant application a database for one of its sub-applications at runtime (ADR-127 §3):
// created once with its owning role, isolated from every other database, and the same database for the same key on
// every request. The application receives the role's connection only, never administrative rights.
func (e *Emulator) handleAppDatabase(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Tenant string `json:"tenant"`
		App    string `json:"app"`
		Key    string `json:"key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"error": "a database request is JSON: {tenant, app, key}"})
		return
	}
	if req.Tenant == "" || req.App == "" || !subAppKey.MatchString(req.Key) {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"error": "tenant and app are required, and key is lowercase letters, digits and hyphens (at most 41)"})
		return
	}
	if e.Postgres == nil {
		writeJSONResp(w, http.StatusConflict, map[string]any{"error": "this instance runs no supervised PostgreSQL (capabilities.postgres)"})
		return
	}
	adminURL := fmt.Sprintf("postgres://kakt@127.0.0.1:%d/postgres?sslmode=disable", e.Postgres.Port)
	dbName := emuDatabaseName(req.Tenant, req.App, req.Key)
	roleName := emuDatabaseRole(req.Tenant, req.App, req.Key)
	if err := createIsolatedDatabase(r.Context(), adminURL, dbName, roleName); err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]any{"error": fmt.Sprintf("creating the database: %v", err)})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"database": dbName,
		"role":     roleName,
		"url":      fmt.Sprintf("postgres://%s@127.0.0.1:%d/%s?sslmode=disable", roleName, e.Postgres.Port, dbName),
	})
}
