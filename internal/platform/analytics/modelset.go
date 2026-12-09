package analytics

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// AnalyticsModelSet's group, version and kind (ADR-123 §4).
const (
	ModelSetGroup     = "analytics.kamarkat.io"
	ModelSetVersion   = "v1alpha1"
	ModelSetKind      = "AnalyticsModelSet"
	ModelSetResource  = "analyticsmodelsets"
	ModelSetFinalizer = "analytics.kamarkat.io/retire"
)

// ModelSetSpec is the spec of an AnalyticsModelSet.
type ModelSetSpec struct {
	// Artefact is the OCI reference by digest: <repository>@sha256:<hex>.
	Artefact string `json:"artefact"`
	// RefreshSeconds is the build schedule, 300..86400.
	RefreshSeconds int `json:"refreshSeconds"`
	// Models are the model ids to serve; each must be in the artefact.
	Models []string `json:"models"`
	// BuildRequest asks for an immediate build when it changes (activation).
	BuildRequest string `json:"buildRequest,omitempty"`
}

// Phases.
const (
	PhaseAdmitting = "Admitting"
	PhaseBuilding  = "Building"
	PhaseReady     = "Ready"
	PhaseFailed    = "Failed"
)

// Failure reasons, named in status (ADR-123 §4).
const (
	ReasonContractViolation = "ContractViolation"
	ReasonAdmissionFailure  = "AdmissionFailure"
	ReasonDigestMismatch    = "DigestMismatch"
	ReasonFailedModel       = "FailedModel"
	ReasonFailedTest        = "FailedTest"
	ReasonCubeLoadError     = "CubeLoadError"
	ReasonInvalidSpec       = "InvalidSpec"
)

// ModelSetStatus is the status of an AnalyticsModelSet.
type ModelSetStatus struct {
	Phase             string `json:"phase"`
	Reason            string `json:"reason,omitempty"`
	Message           string `json:"message,omitempty"`
	Digest            string `json:"digest,omitempty"`
	ServingSchema     string `json:"servingSchema,omitempty"`
	BuildID           string `json:"buildId,omitempty"`
	Watermark         string `json:"watermark,omitempty"`
	PreviousWatermark string `json:"previousWatermark,omitempty"`
	// RetentionBoundary is the retention boundary the serving build used
	// (RFC 3339): facts that landed before it were dropped. Empty when none.
	RetentionBoundary         string        `json:"retentionBoundary,omitempty"`
	PreviousRetentionBoundary string        `json:"previousRetentionBoundary,omitempty"`
	LastBuildTime             string        `json:"lastBuildTime,omitempty"`
	ObservedBuildRequest      string        `json:"observedBuildRequest,omitempty"`
	ObservedGeneration        int64         `json:"observedGeneration,omitempty"`
	Models                    []ModelStatus `json:"models,omitempty"`
}

// ModelStatus is one model's readiness.
type ModelStatus struct {
	ID      string `json:"id"`
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
}

// Fetched is an artefact as fetched by digest, with its attestation.
type Fetched struct {
	Digest      string
	Files       map[string][]byte
	Attestation Envelope
}

// Environment is what the reconciler needs from where it runs: analytics-
// controller on a managed cluster, or `kakt emu`.
type Environment interface {
	// Fetch fetches an artefact and its attestation by reference.
	Fetch(ctx context.Context, ref string) (Fetched, error)
	// Runner runs dbt.
	Runner() DBTRunner
	// WorkDir is a writable directory for build copies.
	WorkDir() string
	// Publish writes digest's models for app and makes them reachable by the
	// compile probe only.
	Publish(ctx context.Context, app, digest, schema string, models map[string][]byte) error
	// Activate serves a published, probed digest to app's calling workloads.
	Activate(ctx context.Context, app, digest string) error
	// Retire stops Cube serving digest for app and removes its models.
	Retire(ctx context.Context, app, digest string) error
	// ProbeCubes compiles app's digest in Cube and returns the cube names it serves.
	ProbeCubes(ctx context.Context, app, digest string) ([]string, error)
}

// App is one declaring application, as the reconciler sees it.
type App struct {
	ID         string
	Names      Names
	Namespace  string
	AdminDBURL string
	DBT        DBTConnection
	Trust      TrustPolicy
}

// Reconciler reconciles model sets. It holds no state between calls: the
// status is the state, so a restart resumes where it was.
type Reconciler struct {
	Env Environment
	Now func() time.Time
}

// ParseArtefactRef splits <repository>@sha256:<hex>.
func ParseArtefactRef(ref string) (repository, digest string, err error) {
	i := strings.LastIndex(ref, "@")
	if i <= 0 {
		return "", "", fmt.Errorf("artefact %q is not <repository>@sha256:<hex>: a tag is not an immutable reference", ref)
	}
	repository, digest = ref[:i], ref[i+1:]
	if _, err := digestHex(digest); err != nil {
		return "", "", err
	}
	return repository, digest, nil
}

func failed(st ModelSetStatus, reason, msg string) ModelSetStatus {
	if st.BuildID != "" {
		// A failed build leaves the current one serving (ADR-123 §6).
		st.Phase = PhaseReady
	} else {
		st.Phase = PhaseFailed
	}
	st.Reason, st.Message = reason, msg
	return st
}

// Reconcile admits, builds when due, publishes and probes. It returns the new
// status and when to reconcile next.
func (r *Reconciler) Reconcile(ctx context.Context, app App, generation int64, spec ModelSetSpec, st ModelSetStatus) (ModelSetStatus, time.Duration) {
	st.ObservedGeneration = generation
	_, digest, err := ParseArtefactRef(spec.Artefact)
	if err != nil {
		return failed(st, ReasonInvalidSpec, err.Error()), 0
	}
	if spec.RefreshSeconds < MinRefreshSeconds || spec.RefreshSeconds > MaxRefreshSeconds {
		return failed(st, ReasonInvalidSpec, fmt.Sprintf("refreshSeconds must be between %d and %d", MinRefreshSeconds, MaxRefreshSeconds)), 0
	}
	if len(spec.Models) == 0 {
		return failed(st, ReasonInvalidSpec, "models must name at least one model id"), 0
	}
	if st.Digest != "" && st.Digest != digest {
		return failed(st, ReasonInvalidSpec, "the artefact digest of a model set can't change: apply a new model set for a new release"), 0
	}
	st.Digest = digest

	fetched, err := r.Env.Fetch(ctx, spec.Artefact)
	if err != nil {
		return failed(st, ReasonAdmissionFailure, err.Error()), time.Minute
	}
	if fetched.Digest != digest {
		return failed(st, ReasonDigestMismatch, fmt.Sprintf("fetched %s, the model set names %s", fetched.Digest, digest)), 0
	}
	if _, err := VerifyAttestation(fetched.Attestation, digest, app.Trust); err != nil {
		reason := ReasonAdmissionFailure
		if strings.Contains(err.Error(), "digest mismatch") {
			reason = ReasonDigestMismatch
		}
		return failed(st, reason, err.Error()), 0
	}
	art, err := Admit(fetched.Files)
	if err != nil {
		reason := ReasonContractViolation
		if strings.HasPrefix(err.Error(), "admission:") {
			reason = ReasonAdmissionFailure
		}
		return failed(st, reason, err.Error()), 0
	}
	byID := map[string]ModelEntry{}
	for _, m := range art.Manifest.Models {
		byID[m.ID] = m
	}
	for _, id := range spec.Models {
		if _, ok := byID[id]; !ok {
			return failed(st, ReasonContractViolation, fmt.Sprintf("model %q is not in the artefact", id)), 0
		}
	}

	now := r.Now()
	due := st.BuildID == "" || spec.BuildRequest != st.ObservedBuildRequest
	if !due && st.LastBuildTime != "" {
		last, perr := time.Parse(time.RFC3339, st.LastBuildTime)
		due = perr != nil || !now.Before(last.Add(time.Duration(spec.RefreshSeconds)*time.Second))
	}
	if due {
		proj, err := os.MkdirTemp(r.Env.WorkDir(), "build-")
		if err != nil {
			return failed(st, ReasonFailedModel, err.Error()), time.Minute
		}
		defer os.RemoveAll(proj)
		for p, b := range art.Files {
			if !strings.HasPrefix(p, "dbt/") {
				continue
			}
			dst := filepath.Join(proj, strings.TrimPrefix(p, "dbt/"))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return failed(st, ReasonFailedModel, err.Error()), time.Minute
			}
			if err := os.WriteFile(dst, b, 0o644); err != nil {
				return failed(st, ReasonFailedModel, err.Error()), time.Minute
			}
		}
		res, err := Build(ctx, app.AdminDBURL, app.Names, digest, proj, app.DBT, r.Env.Runner())
		st.ObservedBuildRequest = spec.BuildRequest
		if err != nil {
			reason := ReasonFailedModel
			if strings.HasPrefix(err.Error(), "failed test") {
				reason = ReasonFailedTest
			}
			return failed(st, reason, err.Error()), time.Duration(spec.RefreshSeconds) * time.Second
		}
		st.BuildID, st.Watermark, st.PreviousWatermark = res.BuildID, res.Bounds.Watermark, res.Bounds.Previous
		st.RetentionBoundary, st.PreviousRetentionBoundary = res.Bounds.RetentionBoundary, res.Bounds.PreviousRetentionBoundary
		st.LastBuildTime = now.UTC().Format(time.RFC3339)
	}

	schema, _ := ServingSchema(digest)
	st.ServingSchema = schema
	served := Artefact{Manifest: ArtefactManifest{SchemaVersion: 1, Models: nil}, Files: art.Files}
	for _, id := range spec.Models {
		served.Manifest.Models = append(served.Manifest.Models, byID[id])
	}
	mats, err := MaterialiseCubeModels(served)
	if err != nil {
		return failed(st, ReasonContractViolation, err.Error()), 0
	}
	if err := r.Env.Publish(ctx, app.ID, digest, schema, mats); err != nil {
		return failed(st, ReasonCubeLoadError, err.Error()), time.Minute
	}
	cubes, err := r.Env.ProbeCubes(ctx, app.ID, digest)
	if err != nil {
		_ = r.Env.Retire(ctx, app.ID, digest)
		st.BuildID = ""
		return failed(st, ReasonCubeLoadError, err.Error()), time.Minute
	}
	have := map[string]bool{}
	for _, c := range cubes {
		have[c] = true
	}
	st.Models = nil
	allReady := true
	for _, id := range spec.Models {
		want, err := cubesIn(art.Files[byID[id].File])
		ms := ModelStatus{ID: id, Ready: err == nil}
		if err != nil {
			ms.Message = err.Error()
		}
		for _, c := range want {
			if !have[c] {
				ms.Ready, ms.Message = false, fmt.Sprintf("cube %s did not load", c)
			}
		}
		allReady = allReady && ms.Ready
		st.Models = append(st.Models, ms)
	}
	if !allReady {
		_ = r.Env.Retire(ctx, app.ID, digest)
		st.BuildID = ""
		return failed(st, ReasonCubeLoadError, "not every declared model loaded in Cube"), time.Minute
	}
	if err := r.Env.Activate(ctx, app.ID, digest); err != nil {
		return failed(st, ReasonCubeLoadError, err.Error()), time.Minute
	}
	st.Phase, st.Reason, st.Message = PhaseReady, "", ""
	next := time.Duration(spec.RefreshSeconds) * time.Second
	if last, perr := time.Parse(time.RFC3339, st.LastBuildTime); perr == nil {
		next = time.Until(last.Add(time.Duration(spec.RefreshSeconds) * time.Second))
		if next < time.Second {
			next = time.Second
		}
	}
	return st, next
}

// Finalize retires a deleted model set in ADR-123 §4's order: stop serving,
// then (the caller has already cancelled any running build) drop its schemas.
func (r *Reconciler) Finalize(ctx context.Context, app App, spec ModelSetSpec) error {
	_, digest, err := ParseArtefactRef(spec.Artefact)
	if err != nil {
		return nil // nothing was ever built for an invalid reference
	}
	if err := r.Env.Retire(ctx, app.ID, digest); err != nil {
		return fmt.Errorf("stop serving %s: %w", digest, err)
	}
	return DropModelSet(ctx, app.AdminDBURL, app.Names, digest)
}

// cubesIn lists a model file's public cubes: the ones Cube's /meta reports.
// A `public: false` cube is reached only through joins; a compile error in it
// still fails /meta for the whole model set.
func cubesIn(b []byte) ([]string, error) {
	var doc struct {
		Cubes []struct {
			Name   string `yaml:"name"`
			Public *bool  `yaml:"public"`
		} `yaml:"cubes"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range doc.Cubes {
		if c.Public != nil && !*c.Public {
			continue
		}
		out = append(out, c.Name)
	}
	sort.Strings(out)
	return out, nil
}
