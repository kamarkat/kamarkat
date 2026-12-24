package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/emulator"
)

func newEmuAppCmd() *cobra.Command {
	var name string
	var useWorktree bool
	restartCmd := &cobra.Command{
		Use:   "restart <app>",
		Short: "Restart one declared app without stopping other apps or losing instance state",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			appName := strings.TrimSpace(args[0])
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, fmt.Sprintf("%s/__emu/apps/%s/restart", desc.Endpoints.Control, appName), nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("restarting app %q failed (%d): %s", appName, status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	restartCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	restartCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")

	var modeName string
	var modeWorktree bool
	modeCmd := &cobra.Command{
		Use:   "mode <app> <release|source>",
		Short: "Switch one declared app between release and source without stopping other apps or losing state",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, modeName, modeWorktree)
			if err != nil {
				return err
			}
			appName := strings.TrimSpace(args[0])
			targetMode := strings.ToLower(strings.TrimSpace(args[1]))
			payload, _ := json.Marshal(map[string]string{"mode": targetMode})
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, fmt.Sprintf("%s/__emu/apps/%s/mode", desc.Endpoints.Control, url.PathEscape(appName)), bytes.NewReader(payload))
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("switching app %q mode failed (%d): %s", appName, status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	modeCmd.Flags().StringVar(&modeName, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	modeCmd.Flags().BoolVar(&modeWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")

	parent := &cobra.Command{
		Use:   "app",
		Short: "Manage individual declared apps in a running emulator",
	}
	parent.AddCommand(restartCmd, modeCmd)
	return parent
}

func newEmuSandboxCmd() *cobra.Command {
	var name, namespace string
	var useWorktree, podOnly bool
	recycleCmd := &cobra.Command{
		Use:   "recycle <sandbox-or-session-id>",
		Short: "Stop a session sandbox (preserving its durable workspace) so the next wake starts fresh",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			sbName := strings.TrimSpace(args[0])
			q := ""
			var parts []string
			if namespace != "" {
				parts = append(parts, "namespace="+namespace)
			}
			if podOnly {
				parts = append(parts, "podOnly=true")
			}
			if len(parts) > 0 {
				q = "?" + strings.Join(parts, "&")
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, fmt.Sprintf("%s/__emu/sandboxes/%s/recycle%s", desc.Endpoints.Control, sbName, q), nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("recycling sandbox %q failed (%d): %s", sbName, status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	recycleCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	recycleCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	recycleCmd.Flags().StringVar(&namespace, "namespace", "", "Kubernetes namespace of the sandbox (defaults to instance namespace)")
	recycleCmd.Flags().BoolVar(&podOnly, "pod-only", false, "Delete only the Pod so the controller immediately replaces it in-place")

	parent := &cobra.Command{
		Use:   "sandbox",
		Short: "Manage running EphemeralJob sandboxes",
	}
	parent.AddCommand(recycleCmd)
	return parent
}

func newEmuSnapshotCmd() *cobra.Command {
	var name string
	var useWorktree bool
	saveCmd := &cobra.Command{
		Use:   "save [snapshot-name]",
		Short: "Save a full on-disk snapshot (Postgres, GitHub, Analytics, Gateway, OpenFGA, workspaces)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			snapName := "default"
			if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
				snapName = strings.TrimSpace(args[0])
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, fmt.Sprintf("%s/__emu/snapshot?name=%s", desc.Endpoints.Control, snapName), nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("snapshot save %q failed (%d): %s", snapName, status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	saveCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	saveCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")

	restoreCmd := &cobra.Command{
		Use:   "restore [snapshot-name]",
		Short: "Restore an on-disk snapshot without losing running daemon bindings",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			snapName := "default"
			if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
				snapName = strings.TrimSpace(args[0])
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, fmt.Sprintf("%s/__emu/restore?name=%s", desc.Endpoints.Control, snapName), nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("snapshot restore %q failed (%d): %s", snapName, status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	restoreCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	restoreCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List saved on-disk snapshots for a running instance",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodGet, desc.Endpoints.Control+"/__emu/snapshot", nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("snapshot list failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	listCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	listCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")

	parent := &cobra.Command{
		Use:   "snapshot",
		Short: "Save, restore, or list full on-disk snapshots of a running instance",
	}
	parent.AddCommand(saveCmd, restoreCmd, listCmd)
	return parent
}

func newEmuApplyCmd() *cobra.Command {
	var cfgPath, name string
	var useWorktree bool
	c := &cobra.Command{
		Use:   "apply",
		Short: "Apply a modified kamarkat-emu.yaml to a running instance without losing state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			resolvedCfg := cfgPath
			if resolvedCfg == "" {
				resolvedCfg = desc.ConfigFile
			}
			if resolvedCfg == "" {
				if _, statErr := os.Stat("kamarkat-emu.yaml"); statErr == nil {
					resolvedCfg = "kamarkat-emu.yaml"
				}
			}
			if resolvedCfg != "" {
				if abs, aErr := filepath.Abs(resolvedCfg); aErr == nil {
					resolvedCfg = abs
				}
			}
			payload, _ := json.Marshal(map[string]string{"configPath": resolvedCfg})
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, desc.Endpoints.Control+"/__emu/apply", bytes.NewReader(payload))
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("apply failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	c.Flags().StringVarP(&cfgPath, "config", "c", "", "Path to kamarkat-emu.yaml (defaults to running instance config or auto-discovery)")
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	return c
}

func applyLiveConfig(ctx context.Context, existing emulator.InstanceDescriptor, cfgPath string) (emulator.InstanceDescriptor, error) {
	resolvedCfg := cfgPath
	if resolvedCfg == "" {
		resolvedCfg = existing.ConfigFile
	}
	if resolvedCfg != "" {
		if abs, err := filepath.Abs(resolvedCfg); err == nil {
			resolvedCfg = abs
		}
	}
	payload, _ := json.Marshal(map[string]string{"configPath": resolvedCfg})
	out, status, err := doControlJSON(ctx, http.MethodPost, existing.Endpoints.Control+"/__emu/apply", bytes.NewReader(payload))
	if err != nil {
		return emulator.InstanceDescriptor{}, fmt.Errorf("applying updated config to running instance %q: %w", existing.Name, err)
	}
	if status == http.StatusConflict {
		return emulator.InstanceDescriptor{}, fmt.Errorf("running instance %q requires restart for immutable config change (%s); run `kakt emu down --name %s` and re-run `kakt emu up`", existing.Name, strings.TrimSpace(string(out)), existing.Name)
	}
	if status >= 400 {
		return emulator.InstanceDescriptor{}, fmt.Errorf("applying updated config to instance %q failed (%d): %s", existing.Name, status, strings.TrimSpace(string(out)))
	}
	updated, err := fetchLiveDescriptor(ctx, existing)
	if err == nil {
		return updated, nil
	}
	updated, err = emulator.LoadDescriptor(existing.Name)
	if err == nil {
		return updated, nil
	}
	return existing, nil
}

func loadHealthyInstance(cmd *cobra.Command, explicitName string, useWorktree bool) (emulator.InstanceDescriptor, error) {
	resolvedName := resolveInstanceName(cmd, explicitName, useWorktree)
	desc, err := emulator.LoadDescriptor(resolvedName)
	if err != nil {
		return emulator.InstanceDescriptor{}, fmt.Errorf("loading instance %q: %w", resolvedName, err)
	}
	if !emulator.IsAlive(cmd.Context(), desc) {
		return emulator.InstanceDescriptor{}, fmt.Errorf("instance %q (pid=%d) is not healthy", resolvedName, desc.PID)
	}
	if live, lErr := fetchLiveDescriptor(cmd.Context(), desc); lErr == nil {
		return live, nil
	}
	return desc, nil
}

func fetchLiveDescriptor(ctx context.Context, desc emulator.InstanceDescriptor) (emulator.InstanceDescriptor, error) {
	if strings.TrimSpace(desc.Endpoints.Control) == "" {
		return desc, fmt.Errorf("missing control endpoint")
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, status, err := doControlJSON(cctx, http.MethodGet, strings.TrimRight(desc.Endpoints.Control, "/")+"/__emu/status", nil)
	if err != nil {
		return desc, err
	}
	if status >= 400 {
		return desc, fmt.Errorf("status %d: %s", status, strings.TrimSpace(string(out)))
	}
	var live emulator.InstanceDescriptor
	if err := json.Unmarshal(out, &live); err != nil {
		return desc, err
	}
	if live.ConfigFile == "" {
		live.ConfigFile = desc.ConfigFile
	}
	return live, nil
}

func newEmuModeCmd() *cobra.Command {
	var name string
	var useWorktree bool
	c := &cobra.Command{
		Use:   "mode <release|source>",
		Short: "Switch all declared apps in a running instance between release and source without stopping platform state or changing ports",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			targetMode := strings.ToLower(strings.TrimSpace(args[0]))
			payload, _ := json.Marshal(map[string]string{"mode": targetMode})
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, desc.Endpoints.Control+"/__emu/mode", bytes.NewReader(payload))
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("switching instance mode failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	return c
}

func newEmuURLsCmd() *cobra.Command {
	var name string
	var useWorktree, asJSON bool
	c := &cobra.Command{
		Use:   "urls",
		Short: "Print all current user-facing and platform URLs for a running instance",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodGet, desc.Endpoints.Control+"/__emu/urls", nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("fetching urls failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			if asJSON {
				fmt.Println(string(prettyJSON(out)))
				return nil
			}
			var payload struct {
				Name      string                       `json:"name"`
				Mode      string                       `json:"mode"`
				Endpoints emulator.Endpoints           `json:"endpoints"`
				AppURLs   map[string]map[string]string `json:"appUrls"`
				AppModes  map[string]string            `json:"appModes"`
			}
			if err := json.Unmarshal(out, &payload); err != nil {
				fmt.Println(string(prettyJSON(out)))
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			_, _ = fmt.Fprintf(tw, "INSTANCE\t%s\t(mode=%s)\n", payload.Name, payload.Mode)
			_, _ = fmt.Fprintf(tw, "Gateway\t%s\t\n", payload.Endpoints.Gateway)
			_, _ = fmt.Fprintf(tw, "Control\t%s\t\n", payload.Endpoints.Control)
			_, _ = fmt.Fprintf(tw, "OIDC\t%s\t\n", payload.Endpoints.OIDCIssuer)
			if payload.Endpoints.GitHubWeb != "" {
				_, _ = fmt.Fprintf(tw, "GitHub Web\t%s\t\n", payload.Endpoints.GitHubWeb)
				_, _ = fmt.Fprintf(tw, "GitHub API\t%s\t\n", payload.Endpoints.GitHubAPI)
			}
			if payload.Endpoints.Gitea != "" {
				_, _ = fmt.Fprintf(tw, "Gitea\t%s\t(sign-in: %s)\n", payload.Endpoints.Gitea, payload.Endpoints.GiteaAdminFile)
			}
			if payload.Endpoints.PreviewHost != "" {
				_, _ = fmt.Fprintf(tw, "Preview Host\t%s\t\n", payload.Endpoints.PreviewHost)
			}
			var appNames []string
			for k := range payload.AppURLs {
				appNames = append(appNames, k)
			}
			sort.Strings(appNames)
			for _, appName := range appNames {
				ports := payload.AppURLs[appName]
				var portNames []string
				for pk := range ports {
					portNames = append(portNames, pk)
				}
				sort.Strings(portNames)
				for _, pk := range portNames {
					_, _ = fmt.Fprintf(tw, "App %s.%s\t%s\t(mode=%s)\n", appName, pk, ports[pk], payload.AppModes[appName])
				}
			}
			var dbKeys []string
			for k := range payload.Endpoints.Databases {
				dbKeys = append(dbKeys, k)
			}
			sort.Strings(dbKeys)
			for _, dk := range dbKeys {
				_, _ = fmt.Fprintf(tw, "DB %s\t%s\t\n", dk, payload.Endpoints.Databases[dk])
			}
			return tw.Flush()
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&asJSON, "json", false, "Output raw JSON")
	return c
}

func newEmuLogsCmd() *cobra.Command {
	var name string
	var useWorktree, follow, showPath bool
	var tail int
	c := &cobra.Command{
		Use:   "logs <app>",
		Short: "Read or follow persistent stdout/stderr logs for a declared app",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			appName := strings.TrimSpace(args[0])
			if showPath {
				if st, ok := desc.AppStatuses[appName]; ok && st.LogFile != "" {
					fmt.Println(st.LogFile)
					return nil
				}
				return fmt.Errorf("log path not recorded for app %q", appName)
			}
			targetURL := fmt.Sprintf("%s/__emu/apps/%s/logs?tail=%d&follow=%t",
				strings.TrimRight(desc.Endpoints.Control, "/"),
				url.PathEscape(appName),
				tail,
				follow,
			)
			client := &http.Client{}
			if !follow {
				client.Timeout = 15 * time.Second
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodGet, targetURL, nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 400 {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
				return fmt.Errorf("reading logs for app %q failed (%d): %s", appName, resp.StatusCode, strings.TrimSpace(string(body)))
			}
			_, err = io.Copy(os.Stdout, resp.Body)
			if err != nil && cmd.Context().Err() != nil {
				return nil
			}
			return err
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVarP(&follow, "follow", "f", false, "Follow log output continuously")
	c.Flags().IntVarP(&tail, "tail", "n", 200, "Number of lines from the end of logs to show (0 = all)")
	c.Flags().BoolVar(&showPath, "path", false, "Print the on-disk log file path for the app and exit")
	return c
}

func newEmuGitHubCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:   "github",
		Short: "Inspect repository sync drift, sync local commits, and manage App repository access in the local GitHub stand-in",
	}

	var statusName string
	var statusWorktree bool
	var fromSpecs []string
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Compare emulated GitHub repository branch HEAD commits against local checkouts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := loadHealthyInstance(cmd, statusName, statusWorktree)
			if err != nil {
				return err
			}
			q := url.Values{}
			for _, f := range fromSpecs {
				q.Add("from", f)
			}
			target := desc.Endpoints.Control + "/__emu/github/status"
			if enc := q.Encode(); enc != "" {
				target += "?" + enc
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodGet, target, nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("github status failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	statusCmd.Flags().StringVar(&statusName, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	statusCmd.Flags().BoolVar(&statusWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	statusCmd.Flags().StringArrayVar(&fromSpecs, "from", nil, "Local checkout override in owner/repo=/path form (repeatable)")

	var syncName, fromDir, ref string
	var syncWorktree bool
	syncCmd := &cobra.Command{
		Use:   "sync <owner/repo>",
		Short: "Push a chosen local commit (default HEAD) into an emulated GitHub repository branch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc, err := loadHealthyInstance(cmd, syncName, syncWorktree)
			if err != nil {
				return err
			}
			owner, repoName, ok := strings.Cut(strings.TrimSpace(args[0]), "/")
			if !ok || owner == "" || repoName == "" {
				return fmt.Errorf("expected <owner>/<repo>, got %q", args[0])
			}
			resolvedFrom := strings.TrimSpace(fromDir)
			if resolvedFrom != "" {
				if abs, aErr := filepath.Abs(resolvedFrom); aErr == nil {
					resolvedFrom = abs
				}
			}
			payload, _ := json.Marshal(map[string]string{
				"sourceRepo": resolvedFrom,
				"ref":        strings.TrimSpace(ref),
			})
			target := fmt.Sprintf("%s/__emu/github/repos/%s/%s/sync",
				desc.Endpoints.Control,
				url.PathEscape(owner),
				url.PathEscape(repoName),
			)
			out, status, err := doControlJSON(cmd.Context(), http.MethodPost, target, bytes.NewReader(payload))
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("github sync failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			var res struct {
				Dirty      bool     `json:"dirty"`
				DirtyFiles []string `json:"dirtyFiles"`
			}
			if json.Unmarshal(out, &res) == nil && res.Dirty {
				fmt.Fprintf(os.Stderr, "warning: local working tree has uncommitted changes (%v); synced committed ref only\n", res.DirtyFiles)
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	syncCmd.Flags().StringVar(&syncName, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	syncCmd.Flags().BoolVar(&syncWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	syncCmd.Flags().StringVar(&fromDir, "from", "", "Path to local git repository checkout (defaults to configured sourceRepo)")
	syncCmd.Flags().StringVar(&ref, "ref", "HEAD", "Commit SHA, branch, or tag in the local checkout to sync")

	accessCmd := newEmuGitHubAccessCmd()
	parent.AddCommand(statusCmd, syncCmd, accessCmd)
	return parent
}

func newEmuGitHubAccessCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:   "access",
		Short: "Inspect, grant, or revoke GitHub App installation repository access",
	}

	var listName, listApp, listRepo string
	var listWorktree bool
	listCmd := &cobra.Command{
		Use:   "list",
		Short: "List GitHub installations, repositories, and App ACLs",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := loadHealthyInstance(cmd, listName, listWorktree)
			if err != nil {
				return err
			}
			q := url.Values{}
			if listApp != "" {
				q.Set("appId", listApp)
			}
			if listRepo != "" {
				q.Set("repo", listRepo)
			}
			target := desc.Endpoints.Control + "/__emu/github/access"
			if enc := q.Encode(); enc != "" {
				target += "?" + enc
			}
			out, status, err := doControlJSON(cmd.Context(), http.MethodGet, target, nil)
			if err != nil {
				return err
			}
			if status >= 400 {
				return fmt.Errorf("github access list failed (%d): %s", status, strings.TrimSpace(string(out)))
			}
			fmt.Println(string(prettyJSON(out)))
			return nil
		},
	}
	listCmd.Flags().StringVar(&listName, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	listCmd.Flags().BoolVar(&listWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	listCmd.Flags().StringVar(&listApp, "app", "", "Filter by GitHub App ID")
	listCmd.Flags().StringVar(&listRepo, "repo", "", "Filter by owner/repo")

	makeMutCmd := func(use, short, endpoint string) *cobra.Command {
		var name, appID, repoFull string
		var instID int64
		var useWorktree bool
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				desc, err := loadHealthyInstance(cmd, name, useWorktree)
				if err != nil {
					return err
				}
				payload, _ := json.Marshal(map[string]any{
					"appId":          appID,
					"repo":           repoFull,
					"installationId": instID,
				})
				out, status, err := doControlJSON(cmd.Context(), http.MethodPost, desc.Endpoints.Control+endpoint, bytes.NewReader(payload))
				if err != nil {
					return err
				}
				if status >= 400 {
					return fmt.Errorf("github access %s failed (%d): %s", use, status, strings.TrimSpace(string(out)))
				}
				fmt.Println(string(prettyJSON(out)))
				return nil
			},
		}
		c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
		c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
		c.Flags().StringVar(&appID, "app", "", "GitHub App ID (defaults to configured github.appId)")
		c.Flags().StringVar(&repoFull, "repo", "", "Repository in owner/repo form (or * for all repos in installation)")
		c.Flags().Int64Var(&instID, "installation", 0, "GitHub installation ID")
		return c
	}

	grantCmd := makeMutCmd("grant", "Grant an app access to a repository or installation and emit a signed webhook", "/__emu/github/access/grant")
	revokeCmd := makeMutCmd("revoke", "Revoke an app's access to a repository or installation and emit a signed webhook", "/__emu/github/access/revoke")
	parent.AddCommand(listCmd, grantCmd, revokeCmd)
	return parent
}

func doControlJSON(ctx context.Context, method, targetURL string, body io.Reader) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	return raw, resp.StatusCode, err
}

func prettyJSON(raw []byte) []byte {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return raw
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return raw
	}
	return b
}
