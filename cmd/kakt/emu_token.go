package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/emulator"
)

func newEmuTokenCmd() *cobra.Command {
	var (
		name        string
		useWorktree bool
		caller      string
		kind        string
		target      string
		sub         string
		email       string
		azp         string
		auds        []string
		tenantID    string
		ttlSec      int64
		jsonOut     bool
	)
	c := &cobra.Command{
		Use:   "token",
		Short: "Mint a signed OIDC token for a declared consumer caller or test identity",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptor(resolvedName)
			if err != nil {
				return fmt.Errorf("loading instance %q: %w", resolvedName, err)
			}
			if !emulator.IsAlive(cmd.Context(), desc) {
				return fmt.Errorf("instance %q (pid=%d) is not healthy", resolvedName, desc.PID)
			}
			reqBody := emulator.TokenRequest{
				Subject:  sub,
				Audience: auds,
				Azp:      azp,
				TenantID: tenantID,
				Email:    email,
				Caller:   caller,
				Kind:     kind,
				Target:   target,
				TTLSec:   ttlSec,
			}
			payload, _ := json.Marshal(reqBody)
			httpReq, err := http.NewRequestWithContext(
				cmd.Context(),
				http.MethodPost,
				strings.TrimRight(desc.Endpoints.Control, "/")+"/__emu/auth/token",
				bytes.NewReader(payload),
			)
			if err != nil {
				return err
			}
			httpReq.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(httpReq)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			if resp.StatusCode >= 400 {
				return fmt.Errorf("minting token (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			}
			if jsonOut {
				fmt.Println(strings.TrimSpace(string(raw)))
				return nil
			}
			var out struct {
				AccessToken string `json:"access_token"`
			}
			if err := json.Unmarshal(raw, &out); err != nil {
				return err
			}
			fmt.Println(out.AccessToken)
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().StringVar(&caller, "caller", "", "Declared caller app name (from callers[] or apps[].backendDependencies)")
	c.Flags().StringVar(&kind, "kind", "service", "Caller token kind (service | user)")
	c.Flags().StringVar(&target, "target", "", "Target app name (sets aud to target OIDC_PROJECT_ID)")
	c.Flags().StringVar(&sub, "sub", "", "Subject claim (required for user tokens)")
	c.Flags().StringVar(&email, "email", "", "Email claim (required for user tokens)")
	c.Flags().StringVar(&azp, "azp", "", "Explicit azp/client_id override (when testing undeclared callers)")
	c.Flags().StringArrayVar(&auds, "aud", nil, "Explicit audience claim override")
	c.Flags().StringVar(&tenantID, "tenant", "", "Explicit tenant_id claim override")
	c.Flags().Int64Var(&ttlSec, "ttl", 3600, "Token lifetime in seconds")
	c.Flags().BoolVar(&jsonOut, "json", false, "Print full JSON response instead of raw token")
	return c
}
