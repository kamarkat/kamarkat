package emulator

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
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
	If    string            `yaml:"if"`
	Needs yaml.Node         `yaml:"needs"`
	Env   map[string]string `yaml:"env"`
	Steps []ghWorkflowStep  `yaml:"steps"`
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
	BaseSHA    string
	BeforeSHA  string
	RefName    string
	PRNumber   int
	PRBranch   string
	ActorLogin string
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
	treeOutput, err := g.gitStdout(repo.BareDir, "ls-tree", "-r", "--name-only", ev.HeadSHA)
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
		if diffOut, dErr := g.gitStdout(repo.BareDir, "diff-tree", "--no-commit-id", "--name-only", "-r", compareBase, ev.HeadSHA); dErr == nil {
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
		raw, err := g.gitStdout(repo.BareDir, "show", ev.HeadSHA+":"+wfPath)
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
		HTMLURL:   fmt.Sprintf("https://%s/%s/actions/runs/%d", g.sourceHost, repo.FullName, runID),
		RepoFull:  repo.FullName,
	}
	g.runs[runID] = run
	repoRuns := g.repoRuns[repo.FullName]
	g.repoRuns[repo.FullName] = append(repoRuns, runID)
	g.mu.Unlock()

	g.emitWorkflowWebhook("requested", repo, run)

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
		g.mu.Unlock()

		g.emitWorkflowWebhook("completed", repo, run)
	}()
}

func (g *GitHubServer) executeWorkflowRun(ctx context.Context, repo *ghRepository, wf ghWorkflowFile, run *ghWorkflowRun, ev ghRunTriggerEvent) (string, []ghWorkflowJobRecord) {
	runCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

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

		refName := ev.RefName
		fullRef := ""
		if refName != "" {
			fullRef = "refs/heads/" + refName
		}
		evalCtx := ghExprContext{
			Workspace:   wsDir,
			SHA:         ev.HeadSHA,
			Ref:         fullRef,
			RefName:     refName,
			Repository:  repo.FullName,
			Actor:       actor,
			ServerURL:   fmt.Sprintf("https://%s", g.sourceHost),
			EventName:   ev.EventName,
			RunNumber:   strconv.Itoa(run.RunNumber),
			BaseSHA:     ev.BaseSHA,
			BeforeSHA:   ev.BeforeSHA,
			Token:       installTok,
			StepOutputs: stepOutputs,
		}

		if strings.TrimSpace(jobSpec.If) != "" && !evalConditionExpr(jobSpec.If, evalCtx) {
			jobRecords = append(jobRecords, ghWorkflowJobRecord{
				ID:         g.nextID(),
				Name:       jobName,
				Status:     "completed",
				Conclusion: "skipped",
			})
			continue
		}
		if !overallSuccess {
			jobRecords = append(jobRecords, ghWorkflowJobRecord{
				ID:         g.nextID(),
				Name:       jobName,
				Status:     "completed",
				Conclusion: "skipped",
			})
			continue
		}

		jobEnv := map[string]string{
			"GITHUB_WORKSPACE":              wsDir,
			"GITHUB_SHA":                    ev.HeadSHA,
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
		for k, v := range wf.Env {
			jobEnv[k] = expandGHExpr(v, evalCtx)
		}
		for k, v := range jobSpec.Env {
			jobEnv[k] = expandGHExpr(v, evalCtx)
		}

		jobOK := true
		var stepLogs strings.Builder
		var stepRecs []ghWorkflowStepRecord
		for idx, step := range jobSpec.Steps {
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
				stepErr = g.runUsesAction(runCtx, repo, run.ID, wsDir, step, evalCtx, &stepLogs)
			} else if step.Run != "" {
				outFile := filepath.Join(metaDir, fmt.Sprintf("output-%d", idx))
				_ = os.WriteFile(outFile, nil, 0o600)
				stepEnv["GITHUB_OUTPUT"] = outFile
				rendered := expandGHExpr(step.Run, evalCtx)
				stepErr = g.runShellStep(runCtx, wsDir, stepEnv, rendered, &stepLogs)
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

func buildEventPayloadJSON(ev ghRunTriggerEvent) []byte {
	payload := map[string]any{
		"before": ev.BeforeSHA,
		"after":  ev.HeadSHA,
		"ref":    "refs/heads/" + ev.RefName,
	}
	if ev.EventName == "pull_request" {
		payload["pull_request"] = map[string]any{
			"number": ev.PRNumber,
			"head":   map[string]any{"sha": ev.HeadSHA, "ref": ev.PRBranch},
			"base":   map[string]any{"sha": ev.BaseSHA, "ref": ev.RefName},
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
