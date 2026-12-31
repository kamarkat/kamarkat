package emulator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

var (
	errSnapshotNotFound  = errors.New("snapshot not found")
	analyticsModelSetGVK = schema.GroupVersionKind{
		Group:   analytics.ModelSetGroup,
		Version: analytics.ModelSetVersion,
		Kind:    analytics.ModelSetKind,
	}
	analyticsModelSetListGVK = schema.GroupVersionKind{
		Group:   analytics.ModelSetGroup,
		Version: analytics.ModelSetVersion,
		Kind:    analytics.ModelSetKind + "List",
	}
)

// SnapshotMeta describes a saved on-disk full-instance snapshot under
// <stateDir>/snapshots/<name>/.
type SnapshotMeta struct {
	Name       string    `json:"name"`
	CreatedAt  time.Time `json:"createdAt"`
	ConfigHash string    `json:"configHash,omitempty"`
	Components []string  `json:"components,omitempty"`
	Path       string    `json:"path,omitempty"`
}

func loadPersistedOpenFGAToken(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, "state", "openfga.token"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func savePersistedOpenFGAToken(stateDir, tok string) {
	if stateDir == "" || tok == "" {
		return
	}
	p := filepath.Join(stateDir, "state", "openfga.token")
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(tok), 0o600)
}

func (e *Emulator) listModelSets(ctx context.Context) ([]map[string]any, error) {
	if e.Client == nil || !e.Config.Capabilities.Analytics {
		return nil, nil
	}
	var list unstructured.UnstructuredList
	list.SetGroupVersionKind(analyticsModelSetListGVK)
	if err := e.Client.List(ctx, &list, client.InNamespace(e.Config.Namespace)); err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(list.Items))
	for _, item := range list.Items {
		if !item.GetDeletionTimestamp().IsZero() {
			continue
		}
		rec := map[string]any{
			"name": item.GetName(),
			"spec": item.Object["spec"],
		}
		if labels := item.GetLabels(); len(labels) > 0 {
			rec["labels"] = labels
		}
		out = append(out, rec)
	}
	return out, nil
}

func (e *Emulator) restoreModelSets(ctx context.Context, modelSets []map[string]any) error {
	if e.Client == nil || !e.Config.Capabilities.Analytics {
		return nil
	}
	var existing unstructured.UnstructuredList
	existing.SetGroupVersionKind(analyticsModelSetListGVK)
	if err := e.Client.List(ctx, &existing, client.InNamespace(e.Config.Namespace)); err == nil {
		for i := range existing.Items {
			obj := &existing.Items[i]
			if len(obj.GetFinalizers()) > 0 {
				obj.SetFinalizers(nil)
				_ = e.Client.Update(ctx, obj)
			}
			_ = e.Client.Delete(ctx, obj)
		}
	}
	for _, rec := range modelSets {
		name, _ := rec["name"].(string)
		if name == "" {
			continue
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(analyticsModelSetGVK)
		obj.SetName(name)
		obj.SetNamespace(e.Config.Namespace)
		if labels, ok := rec["labels"].(map[string]any); ok {
			lm := map[string]string{}
			for k, v := range labels {
				lm[k] = fmt.Sprint(v)
			}
			obj.SetLabels(lm)
		}
		obj.Object["spec"] = rec["spec"]
		if err := e.Client.Create(ctx, obj); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	return nil
}

// persistRuntimeState flushes the state components hold in memory (gateway, OpenFGA,
// GitHub, AnalyticsModelSets) to <stateDir> so stopping and restarting kakt emu resumes with zero state loss.
func (e *Emulator) persistRuntimeState(ctx context.Context) error {
	if e == nil || e.stateDir == "" {
		return nil
	}
	// A start that failed before the retained state was loaded holds only empty components: saving them would replace
	// the state the next start resumes from.
	if !e.retainedStateLoaded {
		return nil
	}
	stateRoot := filepath.Join(e.stateDir, "state")
	if err := os.MkdirAll(stateRoot, 0o755); err != nil {
		return err
	}
	// Every component is attempted, so one failure cannot skip the others at shutdown.
	var errs []error
	fail := func(what string, err error) {
		if err != nil {
			errs = append(errs, fmt.Errorf("persisting %s: %w", what, err))
		}
	}
	if e.Gateway != nil {
		fail("gateway", writeJSONFileAtomic(filepath.Join(stateRoot, "gateway.json"), e.Gateway.Snapshot()))
	}
	if e.OpenFGA != nil {
		savePersistedOpenFGAToken(e.stateDir, e.OpenFGA.Token())
		fgaSnap, err := e.OpenFGA.Snapshot(ctx)
		if err == nil {
			err = writeJSONFileAtomic(filepath.Join(stateRoot, "openfga.json"), fgaSnap)
		}
		fail("openfga", err)
	}
	if e.Lakehouse != nil && e.Lakehouse.OpenFGA != nil {
		lgaSnap, err := e.Lakehouse.OpenFGA.Snapshot(ctx)
		if err == nil {
			err = writeJSONFileAtomic(filepath.Join(stateRoot, "lakehouse-openfga.json"), lgaSnap)
		}
		fail("lakehouse openfga", err)
	}
	fail("github", e.GitHub.SaveState())
	modelSetsPath := filepath.Join(stateRoot, "modelsets.json")
	modelSets, err := e.listModelSets(ctx)
	switch {
	case err != nil:
		fail("analytics model sets", err)
	case len(modelSets) > 0:
		fail("analytics model sets", writeJSONFileAtomic(modelSetsPath, modelSets))
	default:
		_ = os.Remove(modelSetsPath)
	}
	if len(e.appModes) > 0 {
		fail("app modes", savePersistedModes(e.stateDir, persistedModes{
			ConfigHash:     e.Config.CanonicalHash(),
			BaseConfigHash: e.baseConfigHash,
			Apps:           e.appModes,
		}))
	}
	return errors.Join(errs...)
}

// loadRetainedRuntimeState reloads previously persisted Gateway, OpenFGA, and
// AnalyticsModelSet state from <stateDir>/state/ during resume startup.
func (e *Emulator) loadRetainedRuntimeState(ctx context.Context) error {
	if e == nil || e.stateDir == "" {
		return nil
	}
	stateRoot := filepath.Join(e.stateDir, "state")
	if raw, err := os.ReadFile(filepath.Join(stateRoot, "gateway.json")); err == nil && e.Gateway != nil {
		var gwSnap GatewaySnapshot
		if jErr := json.Unmarshal(raw, &gwSnap); jErr == nil {
			e.Gateway.Restore(gwSnap)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(stateRoot, "openfga.json")); err == nil && e.OpenFGA != nil {
		var fgaSnap OpenFGASnapshot
		if jErr := json.Unmarshal(raw, &fgaSnap); jErr == nil {
			if rErr := e.OpenFGA.Restore(ctx, fgaSnap); rErr != nil {
				return fmt.Errorf("restoring retained OpenFGA state: %w", rErr)
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(stateRoot, "lakehouse-openfga.json")); err == nil && e.Lakehouse != nil && e.Lakehouse.OpenFGA != nil {
		var lgaSnap OpenFGASnapshot
		if jErr := json.Unmarshal(raw, &lgaSnap); jErr == nil {
			if rErr := e.Lakehouse.OpenFGA.Restore(ctx, lgaSnap); rErr != nil {
				return fmt.Errorf("restoring retained Lakehouse OpenFGA state: %w", rErr)
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(stateRoot, "modelsets.json")); err == nil && e.Analytics != nil {
		var modelSets []map[string]any
		if jErr := json.Unmarshal(raw, &modelSets); jErr == nil && len(modelSets) > 0 {
			if rErr := e.restoreModelSets(ctx, modelSets); rErr != nil {
				return fmt.Errorf("restoring retained AnalyticsModelSets: %w", rErr)
			}
		}
	}
	return nil
}

func validateSnapshotName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		name = "default"
	}
	if name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("invalid snapshot name %q", raw)
	}
	return sanitizeWorkspaceSeg(name), nil
}

// SaveSnapshot captures a full quiesced disk snapshot covering Gateway (S3,
// Credits, Billing), OpenFGA, GitHub stand-in, supervised Postgres PGDATA,
// Analytics (OCI store, models, registry, ModelSets), and sandbox workspaces.
func (e *Emulator) SaveSnapshot(ctx context.Context, rawName string) (SnapshotMeta, error) {
	name, err := validateSnapshotName(rawName)
	if err != nil {
		return SnapshotMeta{}, err
	}
	if ctx == nil {
		ctx = e.runCtx
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	e.snapMu.Lock()
	defer e.snapMu.Unlock()

	snapDir := filepath.Join(e.stateDir, "snapshots", name)
	tmpDir := snapDir + ".tmp-" + fmt.Sprintf("%d", time.Now().UnixNano())
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return SnapshotMeta{}, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	var components []string
	memSnap := snapshotState{CreatedAt: time.Now().UTC(), S3Keys: map[string][]byte{}}

	if e.Gateway != nil {
		gwSnap := e.Gateway.Snapshot()
		memSnap.S3Keys = gwSnap.S3Keys
		if err := writeJSONFileAtomic(filepath.Join(tmpDir, "gateway.json"), gwSnap); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "gateway")
	}
	if e.OpenFGA != nil {
		fgaSnap, fErr := e.OpenFGA.Snapshot(ctx)
		if fErr != nil {
			return SnapshotMeta{}, fErr
		}
		memSnap.OpenFGA = fgaSnap
		if err := writeJSONFileAtomic(filepath.Join(tmpDir, "openfga.json"), fgaSnap); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "openfga")
	}
	if e.Lakehouse != nil && e.Lakehouse.OpenFGA != nil {
		lgaSnap, lErr := e.Lakehouse.OpenFGA.Snapshot(ctx)
		if lErr != nil {
			return SnapshotMeta{}, lErr
		}
		memSnap.LakehouseOpenFGA = lgaSnap
		if err := writeJSONFileAtomic(filepath.Join(tmpDir, "lakehouse-openfga.json"), lgaSnap); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "lakehouse-openfga")
	}
	if e.GitHub != nil {
		if err := e.GitHub.Snapshot(filepath.Join(tmpDir, "github")); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "github")
	}
	if e.Gitea != nil {
		if err := e.Gitea.Snapshot(filepath.Join(tmpDir, "gitea")); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "gitea")
	}
	if e.Analytics != nil {
		if err := e.Analytics.Snapshot(filepath.Join(tmpDir, "analytics")); err != nil {
			return SnapshotMeta{}, err
		}
		if modelSets, mErr := e.listModelSets(ctx); mErr == nil {
			if err := writeJSONFileAtomic(filepath.Join(tmpDir, "modelsets.json"), modelSets); err != nil {
				return SnapshotMeta{}, err
			}
		}
		components = append(components, "analytics")
	}
	wsRoot := filepath.Join(e.stateDir, "workspaces")
	if _, sErr := os.Stat(wsRoot); sErr == nil {
		if err := copyDir(wsRoot, filepath.Join(tmpDir, "workspaces")); err != nil {
			return SnapshotMeta{}, err
		}
		components = append(components, "workspaces")
	}
	if e.Postgres != nil && e.Postgres.Managed {
		if err := e.Postgres.SnapshotPGDATA(ctx, filepath.Join(tmpDir, "postgres")); err != nil {
			return SnapshotMeta{}, fmt.Errorf("snapshotting postgres: %w", err)
		}
		components = append(components, "postgres")
	}

	meta := SnapshotMeta{
		Name:       name,
		CreatedAt:  memSnap.CreatedAt,
		ConfigHash: e.Descriptor.ConfigHash,
		Components: components,
		Path:       snapDir,
	}
	if err := writeJSONFileAtomic(filepath.Join(tmpDir, "meta.json"), meta); err != nil {
		return SnapshotMeta{}, err
	}

	_ = os.RemoveAll(snapDir)
	if err := os.Rename(tmpDir, snapDir); err != nil {
		return SnapshotMeta{}, err
	}
	cleanupTmp = false
	e.snapshots[name] = memSnap

	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "snapshot_save",
			Namespace: e.Config.Namespace,
			Target:    name,
			Message:   fmt.Sprintf("saved disk snapshot %q (%s)", name, strings.Join(components, ",")),
		})
	}
	return meta, nil
}

// ListSnapshots returns all saved on-disk snapshots ordered newest first.
func (e *Emulator) ListSnapshots() ([]SnapshotMeta, error) {
	snapsDir := filepath.Join(e.stateDir, "snapshots")
	entries, err := os.ReadDir(snapsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SnapshotMeta
	for _, ent := range entries {
		if !ent.IsDir() || strings.Contains(ent.Name(), ".tmp-") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(snapsDir, ent.Name(), "meta.json"))
		if err != nil {
			continue
		}
		var meta SnapshotMeta
		if json.Unmarshal(raw, &meta) == nil {
			meta.Path = filepath.Join(snapsDir, ent.Name())
			out = append(out, meta)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// RestoreSnapshot stops active sandboxes, quiesces declared apps and Analytics,
// restores Postgres PGDATA, GitHub stand-in, Analytics, Gateway, OpenFGA, and
// sandbox workspaces from disk snapshot name, then restarts declared apps.
func (e *Emulator) RestoreSnapshot(ctx context.Context, rawName string) (bool, error) {
	name, err := validateSnapshotName(rawName)
	if err != nil {
		return false, err
	}
	if ctx == nil {
		ctx = e.runCtx
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	e.snapMu.Lock()
	defer e.snapMu.Unlock()

	snapDir := filepath.Join(e.stateDir, "snapshots", name)
	_, metaErr := os.Stat(filepath.Join(snapDir, "meta.json"))
	memSnap, hadMem := e.snapshots[name]
	if metaErr != nil && !hadMem {
		return false, fmt.Errorf("%w: %q", errSnapshotNotFound, name)
	}

	// 1. Delete non-app sandboxes/previews cleanly and pause declared app processes
	// so no running process holds stale DB connections or writes during store swap.
	if e.Client != nil {
		var previews computev1alpha1.PreviewAccessList
		if err := e.Client.List(ctx, &previews, client.InNamespace(e.Config.Namespace)); err == nil {
			for i := range previews.Items {
				_ = e.Client.Delete(ctx, &previews.Items[i])
			}
		}
		var jobs computev1alpha1.EphemeralJobList
		if err := e.Client.List(ctx, &jobs, client.InNamespace(e.Config.Namespace)); err == nil {
			for i := range jobs.Items {
				if e.PodRunner != nil {
					_ = e.PodRunner.cleanupEphemeralJobDependents(ctx, e.Config.Namespace, jobs.Items[i].Name)
				}
				_ = e.Client.Delete(ctx, &jobs.Items[i])
			}
		}
		var allPods corev1.PodList
		if err := e.Client.List(ctx, &allPods, client.InNamespace(e.Config.Namespace)); err == nil {
			for i := range allPods.Items {
				p := &allPods.Items[i]
				if p.Labels["kakt.io/managed-app"] != "true" && e.PodRunner != nil {
					e.PodRunner.StopProcAndWait(e.Config.Namespace+"/"+p.Name, 2*time.Second)
					_ = e.Client.Delete(ctx, p)
				}
			}
		}
	}
	if e.PodRunner != nil {
		for _, app := range e.Config.Apps {
			key := e.Config.Namespace + "/app-" + app.Name
			e.PodRunner.SetRestarting(key, true)
			e.PodRunner.StopProcAndWait(key, 2*time.Second)
		}
		defer func() {
			for _, app := range e.Config.Apps {
				e.PodRunner.SetRestarting(e.Config.Namespace+"/app-"+app.Name, false)
			}
		}()
	}

	// 2. Restore stateful platform engines cleanly.
	if e.Analytics != nil {
		e.Analytics.PauseRuntime()
	}
	if metaErr == nil {
		if e.Postgres != nil && e.Postgres.Managed {
			pgSnap := filepath.Join(snapDir, "postgres")
			if _, err := os.Stat(pgSnap); err == nil {
				if err := e.Postgres.RestorePGDATA(ctx, pgSnap); err != nil {
					return false, fmt.Errorf("restoring postgres snapshot: %w", err)
				}
			}
		}
		if e.Analytics != nil {
			if err := e.Analytics.RestoreAndResume(ctx, filepath.Join(snapDir, "analytics")); err != nil {
				return false, fmt.Errorf("restoring analytics snapshot: %w", err)
			}
			if raw, rErr := os.ReadFile(filepath.Join(snapDir, "modelsets.json")); rErr == nil {
				var modelSets []map[string]any
				if json.Unmarshal(raw, &modelSets) == nil {
					if mErr := e.restoreModelSets(ctx, modelSets); mErr != nil {
						return false, fmt.Errorf("restoring analytics modelsets: %w", mErr)
					}
				}
			}
		}
		if e.GitHub != nil {
			if err := e.GitHub.Restore(filepath.Join(snapDir, "github")); err != nil {
				return false, fmt.Errorf("restoring github snapshot: %w", err)
			}
		}
		if e.Gitea != nil {
			if err := e.Gitea.Restore(ctx, filepath.Join(snapDir, "gitea")); err != nil {
				return false, fmt.Errorf("restoring gitea snapshot: %w", err)
			}
			if err := e.Gitea.Reconcile(ctx, e.Config, e.Clientset); err != nil {
				return false, err
			}
		}
		if e.Gateway != nil {
			if raw, rErr := os.ReadFile(filepath.Join(snapDir, "gateway.json")); rErr == nil {
				var gwSnap GatewaySnapshot
				if jErr := json.Unmarshal(raw, &gwSnap); jErr == nil {
					e.Gateway.Restore(gwSnap)
				}
			}
			e.Gateway.OTLP.Reset()
		}
		if e.OpenFGA != nil {
			if raw, rErr := os.ReadFile(filepath.Join(snapDir, "openfga.json")); rErr == nil {
				var fgaSnap OpenFGASnapshot
				if jErr := json.Unmarshal(raw, &fgaSnap); jErr == nil {
					if rErr := e.OpenFGA.Restore(ctx, fgaSnap); rErr != nil {
						return false, err
					}
				}
			}
		}
		if e.Lakehouse != nil && e.Lakehouse.OpenFGA != nil {
			if raw, rErr := os.ReadFile(filepath.Join(snapDir, "lakehouse-openfga.json")); rErr == nil {
				var lgaSnap OpenFGASnapshot
				if jErr := json.Unmarshal(raw, &lgaSnap); jErr == nil {
					if rErr := e.Lakehouse.OpenFGA.Restore(ctx, lgaSnap); rErr != nil {
						return false, rErr
					}
				}
			}
		}
		wsDst := filepath.Join(e.stateDir, "workspaces")
		_ = os.RemoveAll(wsDst)
		wsSrc := filepath.Join(snapDir, "workspaces")
		if _, err := os.Stat(wsSrc); err == nil {
			if err := copyDir(wsSrc, wsDst); err != nil {
				return false, fmt.Errorf("restoring workspaces: %w", err)
			}
		}
	} else if hadMem {
		e.Gateway.S3.Reset()
		for k, v := range memSnap.S3Keys {
			e.Gateway.S3.Put(k, v)
		}
		if e.OpenFGA != nil {
			if err := e.OpenFGA.Restore(ctx, memSnap.OpenFGA); err != nil {
				return false, err
			}
		}
		if e.Lakehouse != nil && e.Lakehouse.OpenFGA != nil {
			if err := e.Lakehouse.OpenFGA.Restore(ctx, memSnap.LakehouseOpenFGA); err != nil {
				return false, err
			}
		}
	}

	// 3. Restart declared apps cleanly so connection pools reconnect to restored state.
	if len(e.Config.Apps) > 0 && e.PodRunner != nil {
		ordered, err := TopologicalAppOrder(e.Config.Apps)
		if err != nil {
			return false, err
		}
		vc := e.varContextLocked()
		for _, app := range ordered {
			pm := e.appPorts[app.Name]
			mode := e.effectiveAppModeLocked(app)
			target, _, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(e.Config, app, mode, vc, pm, e.Descriptor.Endpoints)
			if err != nil {
				return false, err
			}
			podName := "app-" + app.Name
			if err := applyTelemetry(app, podName, &target, e.Observability); err != nil {
				return false, err
			}
			if e.Analytics != nil {
				if err := e.Analytics.ApplyToApp(app, podName, &target); err != nil {
					return false, err
				}
			}
			if _, err := e.PodRunner.RestartAppPod(ctx, e.Config.Namespace, podName, target, primaryPort, localPorts, portEnvMap); err != nil {
				return false, fmt.Errorf("restarting app %q after restore: %w", app.Name, err)
			}
			if err := waitAppReady(ctx, e.Client, e.Config.Namespace, podName, app, pm, e.PodRunner); err != nil {
				return false, err
			}
		}
	}

	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "snapshot_restore",
			Namespace: e.Config.Namespace,
			Target:    name,
			Message:   fmt.Sprintf("restored disk snapshot %q", name),
		})
	}
	return true, nil
}

func (e *Emulator) handleSaveSnapshot(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	meta, err := e.SaveSnapshot(r.Context(), name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"snapshot":   meta.Name,
		"createdAt":  meta.CreatedAt,
		"components": meta.Components,
		"path":       meta.Path,
	})
}

func (e *Emulator) handleListSnapshots(w http.ResponseWriter, _ *http.Request) {
	snaps, err := e.ListSnapshots()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"snapshots": snaps})
}

func (e *Emulator) handleRestoreSnapshot(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	had, err := e.RestoreSnapshot(r.Context(), name)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errSnapshotNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"restored": name, "hadSnapshot": had})
}

// GitProxyActorAudience is the audience of the Actor token the egress gateway injects for the git proxy, the same
// for an Agent's session Actor and a view Actor (ADR-126 §2).
const GitProxyActorAudience = "kagent-agent-info"

// openFGATokenFile is the file holding the instance's OpenFGA caller credential: the persisted one, or for an
// instance without a state directory, a private temporary copy.
func openFGATokenFile(stateDir, tok string) (string, error) {
	if stateDir != "" {
		savePersistedOpenFGAToken(stateDir, tok)
		return filepath.Join(stateDir, "state", "openfga.token"), nil
	}
	f, err := os.CreateTemp("", "kakt-openfga-token-")
	if err != nil {
		return "", fmt.Errorf("writing the OpenFGA caller credential: %w", err)
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return "", err
	}
	if _, err := f.WriteString(tok); err != nil {
		return "", err
	}
	return f.Name(), nil
}
