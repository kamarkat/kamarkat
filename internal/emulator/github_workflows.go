package emulator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

type ghWorkflowFile struct {
	Name string                   `yaml:"name"`
	On   yaml.Node                `yaml:"on"`
	Env  map[string]string        `yaml:"env"`
	Jobs map[string]ghWorkflowJob `yaml:"jobs"`
}

type ghWorkflowJob struct {
	If string `yaml:"if"`
	// TimeoutMinutes is jobs.<job>.timeout-minutes: how long the job may run before it is cancelled (GitHub's default
	// is 360). Each job has its own limit; GitHub sets none for a run as a whole.
	TimeoutMinutes int                     `yaml:"timeout-minutes"`
	Needs          yaml.Node               `yaml:"needs"`
	Env            map[string]string       `yaml:"env"`
	Services       map[string]ghJobService `yaml:"services"`
	Steps          []ghWorkflowStep        `yaml:"steps"`
}

type ghWorkflowStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Env  map[string]string `yaml:"env"`
	Run  string            `yaml:"run"`
}

type ghTriggerSpec struct {
	Enabled  bool
	Branches []string
	Paths    []string
}

type ghRunTriggerEvent struct {
	EventName  string
	HeadSHA    string
	MergeSHA   string
	BaseSHA    string
	BeforeSHA  string
	RefName    string
	PRNumber   int
	PRBranch   string
	ActorLogin string
}

func (ev ghRunTriggerEvent) checkoutSHA() string {
	if ev.EventName == "pull_request" && ev.MergeSHA != "" {
		return ev.MergeSHA
	}
	return ev.HeadSHA
}

func (g *GitHubServer) computePullRequestMergeCommit(bareDir string, prNumber int, baseSHA, headSHA string) (string, bool, error) {
	baseSHA = strings.TrimSpace(baseSHA)
	headSHA = strings.TrimSpace(headSHA)
	if baseSHA == "" || headSHA == "" {
		return "", false, fmt.Errorf("missing base or head SHA")
	}
	cmd := exec.Command("git", "-C", bareDir, "merge-tree", "--write-tree", baseSHA, headSHA)
	out, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return "", false, nil
		}
		return "", false, fmt.Errorf("git merge-tree: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return "", false, fmt.Errorf("git merge-tree returned empty tree")
	}
	treeSHA := strings.TrimSpace(lines[0])

	commitCmd := exec.Command("git", "-C", bareDir, "commit-tree", treeSHA, "-p", baseSHA, "-p", headSHA, "-m", fmt.Sprintf("Merge %s into %s", headSHA, baseSHA))
	commitCmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=GitHub",
		"GIT_AUTHOR_EMAIL=noreply@github.com",
		"GIT_COMMITTER_NAME=GitHub",
		"GIT_COMMITTER_EMAIL=noreply@github.com",
	)
	commitOut, err := commitCmd.CombinedOutput()
	if err != nil {
		return "", false, fmt.Errorf("git commit-tree: %w (%s)", err, strings.TrimSpace(string(commitOut)))
	}
	mergeSHA := strings.TrimSpace(string(commitOut))
	if _, err := g.gitStdout(bareDir, "update-ref", fmt.Sprintf("refs/pull/%d/merge", prNumber), mergeSHA); err != nil {
		return "", false, fmt.Errorf("updating refs/pull/%d/merge: %w", prNumber, err)
	}
	return mergeSHA, true, nil
}

var ghExprRe = regexp.MustCompile(`\$\{\{\s*(.*?)\s*\}\}`)

func parseWorkflowTrigger(onNode yaml.Node, eventName string) ghTriggerSpec {
	var spec ghTriggerSpec
	switch onNode.Kind {
	case yaml.ScalarNode:
		if strings.TrimSpace(onNode.Value) == eventName {
			spec.Enabled = true
		}
	case yaml.SequenceNode:
		for _, item := range onNode.Content {
			if strings.TrimSpace(item.Value) == eventName {
				spec.Enabled = true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(onNode.Content); i += 2 {
			if strings.TrimSpace(onNode.Content[i].Value) != eventName {
				continue
			}
			spec.Enabled = true
			val := onNode.Content[i+1]
			if val.Kind == yaml.MappingNode {
				var cfg struct {
					Branches []string `yaml:"branches"`
					Paths    []string `yaml:"paths"`
				}
				_ = val.Decode(&cfg)
				spec.Branches = cfg.Branches
				spec.Paths = cfg.Paths
			}
		}
	}
	return spec
}

func parseNeedsList(n yaml.Node) []string {
	switch n.Kind {
	case yaml.ScalarNode:
		if s := strings.TrimSpace(n.Value); s != "" {
			return []string{s}
		}
	case yaml.SequenceNode:
		var out []string
		for _, c := range n.Content {
			if s := strings.TrimSpace(c.Value); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func matchesAnyGlob(files, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, f := range files {
		for _, p := range patterns {
			if matchWorkflowGlob(filepath.ToSlash(f), filepath.ToSlash(strings.TrimSpace(p))) {
				return true
			}
		}
	}
	return false
}

func matchWorkflowGlob(file, pattern string) bool {
	if pattern == "" {
		return false
	}
	if strings.HasSuffix(pattern, "/**") {
		prefix := strings.TrimSuffix(pattern, "/**")
		return file == prefix || strings.HasPrefix(file, prefix+"/")
	}
	if pattern == "**" {
		return true
	}
	ok, err := filepath.Match(pattern, file)
	return err == nil && ok
}

func matchesBranchList(branch string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, b := range allowed {
		if strings.TrimSpace(b) == branch || matchWorkflowGlob(branch, strings.TrimSpace(b)) {
			return true
		}
	}
	return false
}

func (g *GitHubServer) maybeTriggerWorkflows(repo *ghRepository, ev ghRunTriggerEvent) {
	if repo == nil {
		return
	}
	targetSHA := ev.checkoutSHA()
	treeOutput, err := g.gitStdout(repo.BareDir, "ls-tree", "-r", "--name-only", targetSHA)
	if err != nil {
		return
	}
	var wfPaths []string
	for _, line := range strings.Split(strings.TrimSpace(treeOutput), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, ".github/workflows/") && (strings.HasSuffix(line, ".yml") || strings.HasSuffix(line, ".yaml")) {
			wfPaths = append(wfPaths, line)
		}
	}
	if len(wfPaths) == 0 {
		return
	}

	var changedFiles []string
	compareBase := ev.BeforeSHA
	if ev.EventName == "pull_request" && ev.BaseSHA != "" {
		compareBase = ev.BaseSHA
	}
	if compareBase != "" && !strings.HasPrefix(compareBase, "000000") {
		if diffOut, dErr := g.gitStdout(repo.BareDir, "diff-tree", "--no-commit-id", "--name-only", "-r", compareBase, targetSHA); dErr == nil {
			for _, f := range strings.Split(strings.TrimSpace(diffOut), "\n") {
				if strings.TrimSpace(f) != "" {
					changedFiles = append(changedFiles, strings.TrimSpace(f))
				}
			}
		}
	} else {
		for _, line := range strings.Split(strings.TrimSpace(treeOutput), "\n") {
			if strings.TrimSpace(line) != "" {
				changedFiles = append(changedFiles, strings.TrimSpace(line))
			}
		}
	}

	for _, wfPath := range wfPaths {
		raw, err := g.gitStdout(repo.BareDir, "show", targetSHA+":"+wfPath)
		if err != nil {
			continue
		}
		var wf ghWorkflowFile
		if err := yaml.Unmarshal([]byte(raw), &wf); err != nil {
			continue
		}
		trig := parseWorkflowTrigger(wf.On, ev.EventName)
		if !trig.Enabled {
			continue
		}
		if ev.EventName == "push" && !matchesBranchList(ev.RefName, trig.Branches) {
			continue
		}
		if !matchesAnyGlob(changedFiles, trig.Paths) {
			continue
		}
		g.launchWorkflowRun(repo, wfPath, wf, ev)
	}
}

func (g *GitHubServer) launchWorkflowRun(repo *ghRepository, wfPath string, wf ghWorkflowFile, ev ghRunTriggerEvent) {
	runName := strings.TrimSpace(wf.Name)
	if runName == "" {
		runName = filepath.Base(wfPath)
	}
	g.mu.Lock()
	g.nextRunID++
	runID := g.nextRunID
	repo.RunCounter++
	runNum := repo.RunCounter
	now := time.Now().UTC().Format(time.RFC3339)
	run := &ghWorkflowRun{
		ID:        runID,
		RunNumber: runNum,
		Name:      runName,
		Workflow:  filepath.Base(wfPath),
		Event:     ev.EventName,
		HeadSHA:   ev.HeadSHA,
		Status:    "in_progress",
		PRNumber:  ev.PRNumber,
		CreatedAt: now,
		UpdatedAt: now,
		StartedAt: now,
		HTMLURL:   g.webURL(fmt.Sprintf("/%s/actions/runs/%d", repo.FullName, runID)),
		RepoFull:  repo.FullName,
	}
	g.runs[runID] = run
	repoRuns := g.repoRuns[repo.FullName]
	g.repoRuns[repo.FullName] = append(repoRuns, runID)
	g.mu.Unlock()

	g.emitWorkflowWebhook("requested", repo, run)
	g.executeAndRecordRun(repo, wf, run, ev)
}

// executeAndRecordRun runs a workflow run's jobs in the background and records its conclusion, jobs and check runs,
// then sends the `completed` webhook: for a new run and for a re-run of a recorded one alike.
func (g *GitHubServer) executeAndRecordRun(repo *ghRepository, wf ghWorkflowFile, run *ghWorkflowRun, ev ghRunTriggerEvent) {
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		conclusion, jobs := g.executeWorkflowRun(g.ctx, repo, wf, run, ev)
		doneAt := time.Now().UTC().Format(time.RFC3339)

		g.mu.Lock()
		run.Status = "completed"
		run.Conclusion = conclusion
		run.UpdatedAt = doneAt
		run.Jobs = jobs
		repoKey := strings.ToLower(repo.FullName)
		if g.checkRuns[repoKey] == nil {
			g.checkRuns[repoKey] = map[int64]*ghCheckRun{}
		}
		for _, j := range jobs {
			crID := g.nextIDLocked()
			anns := parseCheckAnnotationsFromLog(j.Log)
			g.checkRuns[repoKey][crID] = &ghCheckRun{
				ID:          crID,
				Name:        j.Name,
				HeadSHA:     ev.HeadSHA,
				Status:      "completed",
				Conclusion:  j.Conclusion,
				DetailsURL:  j.HTMLURL,
				HTMLURL:     g.webURL(fmt.Sprintf("/%s/runs/%d", repo.FullName, crID)),
				Annotations: anns,
			}
		}
		g.mu.Unlock()

		g.emitWorkflowWebhook("completed", repo, run)
	}()
}

// defaultJobTimeout is GitHub Actions' timeout-minutes when a job sets none.
const defaultJobTimeout = 360 * time.Minute

// jobTimeout is how long a job may run: its timeout-minutes, else GitHub's default.
func jobTimeout(job ghWorkflowJob) time.Duration {
	if job.TimeoutMinutes > 0 {
		return time.Duration(job.TimeoutMinutes) * time.Minute
	}
	return defaultJobTimeout
}

func (g *GitHubServer) executeWorkflowRun(ctx context.Context, repo *ghRepository, wf ghWorkflowFile, run *ghWorkflowRun, ev ghRunTriggerEvent) (string, []ghWorkflowJobRecord) {
	runCtx := ctx

	// Topological sort over jobs respecting needs:
	jobNames := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		jobNames = append(jobNames, name)
	}
	// Deterministic sorted order before dependency walk.
	sortStrings(jobNames)
	ordered := make([]string, 0, len(jobNames))
	seen := map[string]bool{}
	var visit func(string)
	visit = func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		for _, dep := range parseNeedsList(wf.Jobs[name].Needs) {
			if _, ok := wf.Jobs[dep]; ok {
				visit(dep)
			}
		}
		ordered = append(ordered, name)
	}
	for _, n := range jobNames {
		visit(n)
	}

	installTok := g.mintActionsTokenLockedSafe(repo.InstallationID, []int64{repo.ID})
	actor := ev.ActorLogin
	if actor == "" {
		actor = strings.SplitN(repo.FullName, "/", 2)[0]
	}

	var jobRecords []ghWorkflowJobRecord
	overallSuccess := true

	for _, jobName := range ordered {
		jobSpec := wf.Jobs[jobName]
		wsDir, err := os.MkdirTemp(filepath.Join(g.baseDir, "work"), fmt.Sprintf("run-%d-%s-", run.ID, jobName))
		if err != nil {
			overallSuccess = false
			jobRecords = append(jobRecords, ghWorkflowJobRecord{ID: g.nextID(), Name: jobName, Status: "completed", Conclusion: "failure"})
			continue
		}
		metaDir, mErr := os.MkdirTemp(filepath.Join(g.baseDir, "work"), fmt.Sprintf("meta-%d-%s-", run.ID, jobName))
		if mErr != nil {
			_ = os.RemoveAll(wsDir)
			overallSuccess = false
			jobRecords = append(jobRecords, ghWorkflowJobRecord{ID: g.nextID(), Name: jobName, Status: "completed", Conclusion: "failure"})
			continue
		}
		defer os.RemoveAll(wsDir)
		defer os.RemoveAll(metaDir)

		stepOutputs := map[string]map[string]string{}
		eventPayload := buildEventPayloadJSON(ev)
		eventFile := filepath.Join(metaDir, "event.json")
		_ = os.WriteFile(eventFile, eventPayload, 0o600)

		checkoutSHA := ev.checkoutSHA()
		refName := ev.RefName
		fullRef := ""
		if ev.EventName == "pull_request" && ev.PRNumber > 0 {
			fullRef = fmt.Sprintf("refs/pull/%d/merge", ev.PRNumber)
			refName = fmt.Sprintf("%d/merge", ev.PRNumber)
		} else if refName != "" {
			fullRef = "refs/heads/" + refName
		}
		evalCtx := ghExprContext{
			Workspace:   wsDir,
			SHA:         checkoutSHA,
			Ref:         fullRef,
			RefName:     refName,
			Repository:  repo.FullName,
			Actor:       actor,
			ServerURL:   g.webBaseURL(),
			EventName:   ev.EventName,
			RunNumber:   strconv.Itoa(run.RunNumber),
			BaseSHA:     ev.BaseSHA,
			BeforeSHA:   ev.BeforeSHA,
			Token:       installTok,
			StepOutputs: stepOutputs,
		}

		if strings.TrimSpace(jobSpec.If) != "" && !evalConditionExpr(jobSpec.If, evalCtx) {
			jobRecords = append(jobRecords, ghWorkflowJobRecord{ID: g.nextID(), Name: jobName, Status: "completed", Conclusion: "skipped"})
			continue
		}
		if !overallSuccess {
			jobRecords = append(jobRecords, ghWorkflowJobRecord{ID: g.nextID(), Name: jobName, Status: "completed", Conclusion: "skipped"})
			continue
		}

		jobEnv := map[string]string{
			"GITHUB_WORKSPACE":              wsDir,
			"GITHUB_SHA":                    checkoutSHA,
			"GITHUB_REF":                    fullRef,
			"GITHUB_REF_NAME":               refName,
			"GITHUB_REPOSITORY":             repo.FullName,
			"GITHUB_ACTOR":                  actor,
			"GITHUB_EVENT_NAME":             ev.EventName,
			"GITHUB_EVENT_PATH":             eventFile,
			"GITHUB_RUN_NUMBER":             strconv.Itoa(run.RunNumber),
			"GITHUB_RUN_ID":                 strconv.FormatInt(run.ID, 10),
			"GITHUB_SERVER_URL":             evalCtx.ServerURL,
			"GITHUB_API_URL":                g.APIURL,
			"KAKT_GITHUB_OCI_DIR":           g.ociDir,
			"KAKT_GITHUB_PACKAGE_OVERRIDES": g.overridesFile,
		}
		if g.npmRegistryURL != "" {
			jobEnv["KAKT_NPM_REGISTRY"] = g.npmRegistryURL
			jobEnv["npm_config_registry"] = g.npmRegistryURL
			jobEnv["NPM_CONFIG_REGISTRY"] = g.npmRegistryURL
			// pnpm 11 reads its settings from pnpm_config_* only, never npm_config_*: each package manager is told of the registry.
			jobEnv["pnpm_config_registry"] = g.npmRegistryURL
		}
		for k, v := range wf.Env {
			jobEnv[k] = expandGHExpr(v, evalCtx)
		}
		for k, v := range jobSpec.Env {
			jobEnv[k] = expandGHExpr(v, evalCtx)
		}

		jobOK := true
		var stepLogs strings.Builder
		var stepRecs []ghWorkflowStepRecord
		// The job's service containers run beside its steps, for the job's life (GitHub Actions jobs.<job>.services).
		jobCtx, cancelJob := context.WithTimeout(runCtx, jobTimeout(jobSpec))
		stopServices, svcErr := g.startJobServices(jobCtx, metaDir, jobSpec.Services, &stepLogs)
		if svcErr != nil {
			// As GitHub names it: the job's service containers start in its "Initialize containers" step.
			jobOK = false
			fmt.Fprintf(&stepLogs, "job services: %v\n", svcErr)
			stepRecs = append(stepRecs, ghWorkflowStepRecord{Name: "Initialize containers", Status: "completed", Conclusion: "failure"})
			stopServices = func() {}
		}
		for idx, step := range jobSpec.Steps {
			if !jobOK {
				break
			}
			stepName := step.Name
			if stepName == "" && step.Uses != "" {
				stepName = step.Uses
			}
			if stepName == "" {
				stepName = fmt.Sprintf("step-%d", idx+1)
			}
			if strings.TrimSpace(step.If) != "" && !evalConditionExpr(step.If, evalCtx) {
				stepRecs = append(stepRecs, ghWorkflowStepRecord{Name: stepName, Status: "completed", Conclusion: "skipped"})
				continue
			}

			stepEnv := copyStringMap(jobEnv)
			for k, v := range step.Env {
				stepEnv[k] = expandGHExpr(v, evalCtx)
			}

			var stepErr error
			if step.Uses != "" {
				stepErr = g.runUsesAction(jobCtx, repo, run.ID, wsDir, step, evalCtx, &stepLogs)
			} else if step.Run != "" {
				outFile := filepath.Join(metaDir, fmt.Sprintf("output-%d", idx))
				_ = os.WriteFile(outFile, nil, 0o600)
				stepEnv["GITHUB_OUTPUT"] = outFile
				rendered := expandGHExpr(step.Run, evalCtx)
				stepErr = g.runShellStep(jobCtx, wsDir, stepEnv, rendered, &stepLogs)
				if step.ID != "" {
					stepOutputs[step.ID] = parseGitHubOutputFile(outFile)
				}
			}
			if stepErr != nil {
				jobOK = false
				fmt.Fprintf(&stepLogs, "\nstep %q error: %v\n", stepName, stepErr)
				stepRecs = append(stepRecs, ghWorkflowStepRecord{Name: stepName, Status: "completed", Conclusion: "failure"})
				break
			}
			stepRecs = append(stepRecs, ghWorkflowStepRecord{Name: stepName, Status: "completed", Conclusion: "success"})
		}
		stopServices()
		cancelJob()

		concl := "success"
		if !jobOK {
			concl = "failure"
			overallSuccess = false
		}
		jobRecords = append(jobRecords, ghWorkflowJobRecord{
			ID:         g.nextID(),
			Name:       jobName,
			Status:     "completed",
			Conclusion: concl,
			Steps:      stepRecs,
			Log:        stepLogs.String(),
		})
	}
	if !overallSuccess {
		return "failure", jobRecords
	}
	return "success", jobRecords
}

func (g *GitHubServer) runUsesAction(ctx context.Context, repo *ghRepository, runID int64, wsDir string, step ghWorkflowStep, evalCtx ghExprContext, logOut *strings.Builder) error {
	action := strings.ToLower(strings.TrimSpace(step.Uses))
	switch {
	case strings.HasPrefix(action, "actions/checkout@"):
		cmd := exec.CommandContext(ctx, "git", "clone", "--no-hardlinks", repo.BareDir, wsDir)
		out, err := cmd.CombinedOutput()
		_, _ = logOut.Write(out)
		if err != nil {
			return fmt.Errorf("actions/checkout clone: %w", err)
		}
		co := exec.CommandContext(ctx, "git", "-C", wsDir, "checkout", "-f", evalCtx.SHA)
		out2, err := co.CombinedOutput()
		_, _ = logOut.Write(out2)
		if err != nil {
			return fmt.Errorf("actions/checkout checkout %s: %w", evalCtx.SHA, err)
		}
		return nil
	case strings.HasPrefix(action, "actions/setup-node@"):
		if _, err := exec.LookPath("node"); err != nil {
			return fmt.Errorf("actions/setup-node requires node in PATH: %w", err)
		}
		return nil
	case strings.HasPrefix(action, "oras-project/setup-oras@"):
		if _, err := os.Stat(filepath.Join(g.shimsDir, "oras")); err != nil {
			return fmt.Errorf("oras-project/setup-oras shim missing: %w", err)
		}
		return nil
	case strings.HasPrefix(action, "actions/upload-artifact@"):
		artName := expandGHExpr(step.With["name"], evalCtx)
		if artName == "" {
			artName = "artifact"
		}
		pathsRaw := expandGHExpr(step.With["path"], evalCtx)
		var files []string
		for _, line := range strings.Split(pathsRaw, "\n") {
			p := strings.TrimSpace(line)
			if p == "" {
				continue
			}
			full := filepath.Join(wsDir, filepath.FromSlash(p))
			if info, err := os.Stat(full); err == nil {
				if info.IsDir() {
					_ = filepath.WalkDir(full, func(wp string, d fs.DirEntry, wErr error) error {
						if wErr != nil || d.IsDir() {
							return nil
						}
						if rel, rErr := filepath.Rel(wsDir, wp); rErr == nil {
							files = append(files, filepath.ToSlash(rel))
						}
						return nil
					})
				} else {
					files = append(files, p)
				}
			} else if matches, gErr := filepath.Glob(full); gErr == nil {
				for _, m := range matches {
					if inf, sErr := os.Stat(m); sErr == nil && !inf.IsDir() {
						if rel, rErr := filepath.Rel(wsDir, m); rErr == nil {
							files = append(files, filepath.ToSlash(rel))
						}
					}
				}
			}
		}
		if len(files) == 0 {
			if strings.EqualFold(strings.TrimSpace(step.With["if-no-files-found"]), "error") {
				return fmt.Errorf("upload-artifact %q: no files found for path %q", artName, pathsRaw)
			}
			return nil
		}
		var zbuf bytes.Buffer
		zw := zip.NewWriter(&zbuf)
		for _, rel := range files {
			raw, rErr := os.ReadFile(filepath.Join(wsDir, filepath.FromSlash(rel)))
			if rErr != nil {
				_ = zw.Close()
				return rErr
			}
			fw, cErr := zw.Create(filepath.ToSlash(rel))
			if cErr != nil {
				_ = zw.Close()
				return cErr
			}
			if _, wErr := fw.Write(raw); wErr != nil {
				_ = zw.Close()
				return wErr
			}
		}
		if cErr := zw.Close(); cErr != nil {
			return cErr
		}
		g.mu.Lock()
		artID := g.nextIDLocked()
		dlURL := fmt.Sprintf("%s/repos/%s/actions/artifacts/%d/zip", strings.TrimRight(g.APIURL, "/"), repo.FullName, artID)
		g.artifacts[artID] = &ghRunArtifact{
			ID:                 artID,
			RunID:              runID,
			RepoFull:           repo.FullName,
			Name:               artName,
			ArchiveDownloadURL: dlURL,
			ZipBytes:           zbuf.Bytes(),
		}
		g.runArtifacts[runID] = append(g.runArtifacts[runID], artID)
		g.mu.Unlock()
		return nil
	default:
		return fmt.Errorf("unsupported workflow action %q in local GitHub stand-in", step.Uses)
	}
}

// runnerBashOnce resolves, once per process, the bash that runs workflow steps.
var (
	runnerBashOnce sync.Once
	runnerBashPath string
	runnerBashErr  error
)

// runnerBash returns a bash of major version 4 or later, as GitHub's hosted
// runners provide (ubuntu-latest ships bash 5): workflows use bash 4 syntax such
// as ${VAR,,}. macOS's /bin/bash is 3.2, so the PATH's bash is tried first, then
// the usual package-manager locations; with none, steps fail naming the requirement.
func runnerBash() (string, error) {
	runnerBashOnce.Do(func() {
		candidates := []string{}
		if p, err := exec.LookPath("bash"); err == nil {
			candidates = append(candidates, p)
		}
		candidates = append(candidates, "/opt/homebrew/bin/bash", "/usr/local/bin/bash", "/usr/bin/bash", "/bin/bash")
		seen := map[string]bool{}
		tried := []string{}
		for _, c := range candidates {
			if seen[c] {
				continue
			}
			seen[c] = true
			tried = append(tried, c)
			out, err := exec.Command(c, "-c", "echo ${BASH_VERSINFO[0]}").Output()
			if err != nil {
				continue
			}
			if major, convErr := strconv.Atoi(strings.TrimSpace(string(out))); convErr == nil && major >= 4 {
				runnerBashPath = c
				return
			}
		}
		runnerBashErr = fmt.Errorf("workflow steps need bash 4 or later, as GitHub's hosted runners provide (ubuntu-latest ships bash 5); found none among %s. Install a current bash (on macOS: brew install bash)", strings.Join(tried, ", "))
	})
	return runnerBashPath, runnerBashErr
}

func (g *GitHubServer) runShellStep(ctx context.Context, wsDir string, env map[string]string, script string, logOut *strings.Builder) error {
	bash, err := runnerBash()
	if err != nil {
		logOut.WriteString(err.Error() + "\n")
		return err
	}
	cmd := exec.CommandContext(ctx, bash, "-eo", "pipefail", "-c", script)
	cmd.Dir = wsDir
	fullEnv := make([]string, 0, len(os.Environ())+len(env))
	basePath := os.Getenv("PATH")
	for _, e := range os.Environ() {
		if strings.HasPrefix(e, "PATH=") {
			continue
		}
		fullEnv = append(fullEnv, e)
	}
	fullEnv = append(fullEnv, "PATH="+g.shimsDir+string(os.PathListSeparator)+basePath)
	for k, v := range env {
		fullEnv = append(fullEnv, k+"="+v)
	}
	cmd.Env = fullEnv
	out, err := cmd.CombinedOutput()
	_, _ = logOut.Write(out)
	return err
}

func parseCheckAnnotationsFromLog(logText string) []ghCheckAnnotation {
	var out []ghCheckAnnotation
	for _, rawLine := range strings.Split(logText, "\n") {
		line := strings.TrimSpace(strings.TrimRight(rawLine, "\r"))
		level := ""
		rest := ""
		switch {
		case strings.HasPrefix(line, "::error"):
			level = "failure"
			rest = strings.TrimPrefix(line, "::error")
		case strings.HasPrefix(line, "::warning"):
			level = "warning"
			rest = strings.TrimPrefix(line, "::warning")
		default:
			continue
		}
		metaPart, msg, ok := strings.Cut(rest, "::")
		if !ok {
			continue
		}
		ann := ghCheckAnnotation{
			Path:            ".github/workflows/business-release.yml",
			StartLine:       1,
			EndLine:         1,
			AnnotationLevel: level,
			Message:         strings.TrimSpace(msg),
		}
		metaPart = strings.TrimSpace(metaPart)
		if metaPart != "" {
			for _, kv := range strings.Split(metaPart, ",") {
				k, v, hasEq := strings.Cut(strings.TrimSpace(kv), "=")
				if !hasEq {
					continue
				}
				switch strings.TrimSpace(k) {
				case "file":
					if p := strings.TrimSpace(v); p != "" {
						ann.Path = p
					}
				case "line":
					if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
						ann.StartLine = n
						ann.EndLine = n
					}
				case "endLine":
					if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
						ann.EndLine = n
					}
				}
			}
		}
		out = append(out, ann)
	}
	return out
}

func buildEventPayloadJSON(ev ghRunTriggerEvent) []byte {
	fullRef := "refs/heads/" + ev.RefName
	if ev.EventName == "pull_request" && ev.PRNumber > 0 {
		fullRef = fmt.Sprintf("refs/pull/%d/merge", ev.PRNumber)
	}
	payload := map[string]any{
		"before": ev.BeforeSHA,
		"after":  ev.HeadSHA,
		"ref":    fullRef,
	}
	if ev.EventName == "pull_request" {
		payload["pull_request"] = map[string]any{
			"number":           ev.PRNumber,
			"merge_commit_sha": ev.MergeSHA,
			"head":             map[string]any{"sha": ev.HeadSHA, "ref": ev.PRBranch},
			"base":             map[string]any{"sha": ev.BaseSHA, "ref": ev.RefName},
		}
	}
	b, _ := json.Marshal(payload)
	return b
}

func parseGitHubOutputFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if line == "" {
			continue
		}
		if delimIdx := strings.Index(line, "<<"); delimIdx > 0 {
			key := strings.TrimSpace(line[:delimIdx])
			delim := line[delimIdx+2:]
			var val strings.Builder
			for i++; i < len(lines); i++ {
				cur := strings.TrimRight(lines[i], "\r")
				if cur == delim {
					break
				}
				if val.Len() > 0 {
					val.WriteByte('\n')
				}
				val.WriteString(cur)
			}
			out[key] = val.String()
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(k)] = v
		}
	}
	return out
}

type ghExprContext struct {
	Workspace   string
	SHA         string
	Ref         string
	RefName     string
	Repository  string
	Actor       string
	ServerURL   string
	EventName   string
	RunNumber   string
	BaseSHA     string
	BeforeSHA   string
	Token       string
	StepOutputs map[string]map[string]string
}

func expandGHExpr(s string, ctx ghExprContext) string {
	return ghExprRe.ReplaceAllStringFunc(s, func(tok string) string {
		m := ghExprRe.FindStringSubmatch(tok)
		if len(m) < 2 {
			return tok
		}
		return evalGHValue(strings.TrimSpace(m[1]), ctx)
	})
}

func evalConditionExpr(expr string, ctx ghExprContext) bool {
	expr = strings.TrimSpace(expr)
	if m := ghExprRe.FindStringSubmatch(expr); len(m) == 2 && m[0] == expr {
		expr = strings.TrimSpace(m[1])
	}
	for _, orPart := range strings.Split(expr, "||") {
		allTrue := true
		for _, andPart := range strings.Split(orPart, "&&") {
			if !evalSingleBoolTerm(strings.TrimSpace(andPart), ctx) {
				allTrue = false
				break
			}
		}
		if allTrue {
			return true
		}
	}
	return false
}

func evalSingleBoolTerm(term string, ctx ghExprContext) bool {
	if lhs, rhs, ok := strings.Cut(term, "=="); ok {
		return evalGHValue(strings.TrimSpace(lhs), ctx) == evalGHValue(strings.TrimSpace(rhs), ctx)
	}
	if lhs, rhs, ok := strings.Cut(term, "!="); ok {
		return evalGHValue(strings.TrimSpace(lhs), ctx) != evalGHValue(strings.TrimSpace(rhs), ctx)
	}
	v := evalGHValue(term, ctx)
	return v != "" && v != "false" && v != "0"
}

func evalGHValue(expr string, ctx ghExprContext) string {
	expr = strings.TrimSpace(expr)
	// Handle GitHub ternary/fallback pattern: `A && B || C`
	if strings.Contains(expr, "||") {
		for _, branch := range strings.Split(expr, "||") {
			branch = strings.TrimSpace(branch)
			if strings.Contains(branch, "&&") {
				parts := strings.Split(branch, "&&")
				condOK := true
				for i := 0; i < len(parts)-1; i++ {
					if !evalSingleBoolTerm(strings.TrimSpace(parts[i]), ctx) {
						condOK = false
						break
					}
				}
				if condOK {
					val := evalGHValue(strings.TrimSpace(parts[len(parts)-1]), ctx)
					if val != "" {
						return val
					}
				}
				continue
			}
			val := evalGHValue(branch, ctx)
			if val != "" {
				return val
			}
		}
		return ""
	}
	if strings.HasPrefix(expr, "'") && strings.HasSuffix(expr, "'") && len(expr) >= 2 {
		return expr[1 : len(expr)-1]
	}
	if strings.HasPrefix(expr, "\"") && strings.HasSuffix(expr, "\"") && len(expr) >= 2 {
		return expr[1 : len(expr)-1]
	}
	switch expr {
	case "github.workspace":
		return ctx.Workspace
	case "github.sha":
		return ctx.SHA
	case "github.ref":
		return ctx.Ref
	case "github.ref_name":
		return ctx.RefName
	case "github.repository":
		return ctx.Repository
	case "github.actor":
		return ctx.Actor
	case "github.server_url":
		return ctx.ServerURL
	case "github.event_name":
		return ctx.EventName
	case "github.run_number":
		return ctx.RunNumber
	case "github.event.pull_request.base.sha":
		return ctx.BaseSHA
	case "github.event.before":
		return ctx.BeforeSHA
	case "secrets.GITHUB_TOKEN":
		return ctx.Token
	}
	if strings.HasPrefix(expr, "steps.") {
		rest := strings.Split(strings.TrimPrefix(expr, "steps."), ".")
		if len(rest) == 3 && rest[1] == "outputs" {
			return ctx.StepOutputs[rest[0]][rest[2]]
		}
	}
	return ""
}

func sortStrings(ss []string) {
	for i := 0; i < len(ss); i++ {
		for j := i + 1; j < len(ss); j++ {
			if ss[j] < ss[i] {
				ss[i], ss[j] = ss[j], ss[i]
			}
		}
	}
}

func copyStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// handleRerunWorkflowRun re-runs a completed workflow run, as GitHub's `POST /repos/{owner}/{repo}/actions/runs/{run_id}/rerun`:
// the same run, its next attempt, on the commit and workflow version of its original event. A pull_request run's event
// is its pull request's merge ref, which must still merge the run's head; a run that is still in progress, or whose pull
// request has moved on, is refused.
func (g *GitHubServer) handleRerunWorkflowRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	runID, _ := strconv.ParseInt(r.PathValue("runId"), 10, 64)
	g.mu.RLock()
	run := g.runs[runID]
	var pr *ghPullRequest
	if run != nil {
		for _, p := range g.pulls[strings.ToLower(repo.FullName)] {
			if p.Number == run.PRNumber {
				pr = p
			}
		}
	}
	g.mu.RUnlock()
	if run == nil || !strings.EqualFold(run.RepoFull, repo.FullName) {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if run.Status != "completed" {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "This workflow is already running"})
		return
	}
	if run.Event != "pull_request" || pr == nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("re-running a %s run is not supported by the emulator", run.Event)})
		return
	}
	mergeRef := fmt.Sprintf("refs/pull/%d/merge", pr.Number)
	parents, err := g.gitStdout(repo.BareDir, "rev-parse", mergeRef, mergeRef+"^1", mergeRef+"^2")
	shas := strings.Fields(parents)
	if err != nil || len(shas) != 3 || shas[2] != run.HeadSHA {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("run %d is superseded: pull request #%d no longer merges %s", run.ID, pr.Number, run.HeadSHA)})
		return
	}
	ev := ghRunTriggerEvent{EventName: "pull_request", HeadSHA: run.HeadSHA, MergeSHA: shas[0], BaseSHA: shas[1], PRNumber: pr.Number, PRBranch: pr.HeadRef, RefName: pr.BaseRef}
	wfPath := ".github/workflows/" + run.Workflow
	raw, err := g.gitStdout(repo.BareDir, "show", ev.checkoutSHA()+":"+wfPath)
	if err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("workflow %s is not at %s", wfPath, ev.checkoutSHA())})
		return
	}
	var wf ghWorkflowFile
	if err := yaml.Unmarshal([]byte(raw), &wf); err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("workflow %s does not parse: %v", wfPath, err)})
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	g.mu.Lock()
	run.RunAttempt = max(run.RunAttempt, 1) + 1
	run.Status = "in_progress"
	run.Conclusion = ""
	run.Jobs = nil
	run.StartedAt = now
	run.UpdatedAt = now
	g.mu.Unlock()
	g.emitWorkflowWebhook("requested", repo, run)
	g.executeAndRecordRun(repo, wf, run, ev)
	w.WriteHeader(http.StatusCreated)
}

// handleWorkflowDispatch is GitHub's "create a workflow dispatch event": it runs the named workflow on a branch, as the
// workflow file at that branch's head defines it, when the workflow declares the workflow_dispatch trigger. The
// workflow is named by its file name (business-release.yml) or its path under .github/workflows/.
func (g *GitHubServer) handleWorkflowDispatch(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Ref string `json:"ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Ref) == "" {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "ref is required"})
		return
	}
	branch := strings.TrimPrefix(body.Ref, "refs/heads/")
	sha, err := g.gitStdout(repo.BareDir, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}")
	if err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("No ref found for: %s", body.Ref)})
		return
	}
	sha = strings.TrimSpace(sha)
	wfPath := r.PathValue("workflowId")
	if !strings.HasPrefix(wfPath, ".github/workflows/") {
		wfPath = ".github/workflows/" + wfPath
	}
	raw, err := g.gitStdout(repo.BareDir, "show", sha+":"+wfPath)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	var wf ghWorkflowFile
	if err := yaml.Unmarshal([]byte(raw), &wf); err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("Invalid workflow file: %v", err)})
		return
	}
	if !parseWorkflowTrigger(wf.On, "workflow_dispatch").Enabled {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Workflow does not have 'workflow_dispatch' trigger"})
		return
	}
	g.launchWorkflowRun(repo, wfPath, wf, ghRunTriggerEvent{EventName: "workflow_dispatch", HeadSHA: sha, RefName: branch})
	w.WriteHeader(http.StatusNoContent)
}
