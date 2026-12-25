package emulator

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"sort"
	"strconv"
	"strings"
)

func (g *GitHubServer) releaseWithWebURL(rel *ghRelease) *ghRelease {
	if rel == nil {
		return nil
	}
	copyRel := *rel
	copyRel.HTMLURL = g.webURL(fmt.Sprintf("/%s/releases/tag/%s", rel.RepoFull, rel.TagName))
	return &copyRel
}

func (g *GitHubServer) handleGetWorkflowJobLogs(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	jobID, _ := strconv.ParseInt(r.PathValue("jobId"), 10, 64)
	g.mu.RLock()
	var foundLog string
	found := false
	for _, rid := range g.repoRuns[strings.ToLower(repo.FullName)] {
		run := g.runs[rid]
		if run == nil {
			continue
		}
		for _, j := range run.Jobs {
			if j.ID == jobID {
				foundLog = j.Log
				found = true
				break
			}
		}
		if found {
			break
		}
	}
	g.mu.RUnlock()
	if !found {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(foundLog))
}

func (g *GitHubServer) handleDownloadWorkflowRunLogs(w http.ResponseWriter, r *http.Request) {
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
	var jobs []ghWorkflowJobRecord
	if run != nil && strings.EqualFold(run.RepoFull, repo.FullName) {
		jobs = append([]ghWorkflowJobRecord(nil), run.Jobs...)
	}
	g.mu.RUnlock()
	if run == nil || !strings.EqualFold(run.RepoFull, repo.FullName) {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for i, j := range jobs {
		name := strings.ReplaceAll(j.Name, "/", "_")
		if name == "" {
			name = fmt.Sprintf("job-%d", i+1)
		}
		fw, err := zw.Create(fmt.Sprintf("%d_%s.txt", i+1, name))
		if err != nil {
			_ = zw.Close()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = fw.Write([]byte(j.Log))
	}
	if err := zw.Close(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"run-%d-logs.zip\"", runID))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

var ghWebPageTmpl = template.Must(template.New("ghweb").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<title>{{.Title}}</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; margin: 24px auto; max-width: 980px; padding: 0 16px; color: #1f2328; background: #fff; }
  header { border-bottom: 1px solid #d0d7de; padding-bottom: 12px; margin-bottom: 20px; }
  nav a { margin-right: 14px; color: #0969da; text-decoration: none; font-weight: 500; }
  a { color: #0969da; text-decoration: none; }
  a:hover { text-decoration: underline; }
  .badge { display: inline-block; padding: 2px 8px; border-radius: 12px; font-size: 12px; font-weight: 600; background: #eaeef2; color: #24292f; margin-right: 6px; }
  .badge.success { background: #dafbe1; color: #116329; }
  .badge.failure { background: #ffebe9; color: #cf222e; }
  .badge.open { background: #dafbe1; color: #116329; }
  .card { border: 1px solid #d0d7de; border-radius: 6px; padding: 14px 16px; margin-bottom: 16px; }
  .card h3 { margin: 0 0 10px 0; font-size: 16px; }
  pre { background: #f6f8fa; border: 1px solid #d0d7de; border-radius: 6px; padding: 12px; overflow-x: auto; font-size: 12px; line-height: 1.45; white-space: pre-wrap; }
  ul { margin: 6px 0; padding-left: 20px; }
  li { margin: 4px 0; }
  .muted { color: #656d76; font-size: 13px; }
  code { background: #f6f8fa; padding: 1px 5px; border-radius: 4px; font-size: 12px; }
</style>
</head>
<body>
<header>
  <div><strong><a href="/{{.RepoFull}}">{{.RepoFull}}</a></strong></div>
  <nav style="margin-top:8px;">
    <a href="/{{.RepoFull}}">Code</a>
    <a href="/{{.RepoFull}}/releases">Releases</a>
  </nav>
</header>
{{.Body}}
</body>
</html>`))

func renderGHWebHTML(w http.ResponseWriter, title, repoFull, bodyHTML string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = ghWebPageTmpl.Execute(w, map[string]any{
		"Title":    title,
		"RepoFull": repoFull,
		"Body":     template.HTML(bodyHTML),
	})
}

func badgeClass(s string) string {
	switch strings.ToLower(s) {
	case "success", "open":
		return "success"
	case "failure", "failed":
		return "failure"
	default:
		return ""
	}
}

func (g *GitHubServer) handleWebRepo(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	repoKey := strings.ToLower(repo.FullName)
	g.mu.RLock()
	var prs []*ghPullRequest
	for _, pr := range g.pulls[repoKey] {
		prs = append(prs, pr)
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].Number > prs[j].Number })
	var runs []*ghWorkflowRun
	for _, rid := range g.repoRuns[repoKey] {
		if run := g.runs[rid]; run != nil {
			runs = append(runs, run)
		}
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].ID > runs[j].ID })
	rels := append([]*ghRelease(nil), g.releases[repoKey]...)
	g.mu.RUnlock()

	treeOut, _ := g.gitStdout(repo.BareDir, "ls-tree", "-r", "--name-only", "refs/heads/"+repo.DefaultBranch)
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>%s</h1><p class='muted'>Default branch: <code>%s</code></p>",
		template.HTMLEscapeString(repo.FullName), template.HTMLEscapeString(repo.DefaultBranch)))

	b.WriteString("<div class='card'><h3>Files</h3><ul>")
	for _, f := range strings.Split(strings.TrimSpace(treeOut), "\n") {
		f = strings.TrimSpace(f)
		if f != "" {
			b.WriteString("<li><code>" + template.HTMLEscapeString(f) + "</code></li>")
		}
	}
	b.WriteString("</ul></div>")

	b.WriteString("<div class='card'><h3>Pull Requests</h3><ul>")
	for _, pr := range prs {
		b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> <a href='/%s/pull/%d'>#%d %s</a> <span class='muted'>(%s &rarr; %s)</span></li>",
			badgeClass(pr.State), template.HTMLEscapeString(pr.State), repo.FullName, pr.Number, pr.Number,
			template.HTMLEscapeString(pr.Title), template.HTMLEscapeString(pr.HeadRef), template.HTMLEscapeString(pr.BaseRef)))
	}
	if len(prs) == 0 {
		b.WriteString("<li class='muted'>None</li>")
	}
	b.WriteString("</ul></div>")

	b.WriteString("<div class='card'><h3>Workflow Runs</h3><ul>")
	for _, run := range runs {
		st := run.Conclusion
		if st == "" {
			st = run.Status
		}
		b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> <a href='/%s/actions/runs/%d'>#%d %s</a> <span class='muted'>(%s)</span></li>",
			badgeClass(st), template.HTMLEscapeString(st), repo.FullName, run.ID, run.RunNumber,
			template.HTMLEscapeString(run.Name), template.HTMLEscapeString(run.Event)))
	}
	if len(runs) == 0 {
		b.WriteString("<li class='muted'>None</li>")
	}
	b.WriteString("</ul></div>")

	b.WriteString("<div class='card'><h3>Releases</h3><ul>")
	for _, rel := range rels {
		b.WriteString(fmt.Sprintf("<li><a href='/%s/releases/tag/%s'>%s</a> <span class='muted'>%s</span></li>",
			repo.FullName, template.URLQueryEscaper(rel.TagName), template.HTMLEscapeString(rel.TagName), template.HTMLEscapeString(rel.Name)))
	}
	if len(rels) == 0 {
		b.WriteString("<li class='muted'>None</li>")
	}
	b.WriteString("</ul></div>")

	renderGHWebHTML(w, repo.FullName, repo.FullName, b.String())
}

func (g *GitHubServer) handleWebPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	num, _ := strconv.Atoi(r.PathValue("number"))
	repoKey := strings.ToLower(repo.FullName)
	g.mu.RLock()
	pr := g.pulls[repoKey][num]
	var prRuns []*ghWorkflowRun
	for _, rid := range g.repoRuns[repoKey] {
		if run := g.runs[rid]; run != nil && run.PRNumber == num {
			prRuns = append(prRuns, run)
		}
	}
	var crs []*ghCheckRun
	if pr != nil {
		for _, cr := range g.checkRuns[repoKey] {
			if cr.HeadSHA == pr.HeadSHA {
				crs = append(crs, cr)
			}
		}
	}
	g.mu.RUnlock()
	if pr == nil {
		http.NotFound(w, r)
		return
	}

	diffOut, _ := g.gitStdout(repo.BareDir, "diff", "--name-status", "refs/heads/"+pr.BaseRef+"..."+pr.HeadSHA)
	commitsOut, _ := g.gitStdout(repo.BareDir, "log", "--oneline", "refs/heads/"+pr.BaseRef+".."+pr.HeadSHA)

	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>#%d %s</h1>", pr.Number, template.HTMLEscapeString(pr.Title)))
	b.WriteString(fmt.Sprintf("<p><span class='badge %s'>%s</span> <code>%s</code> &rarr; <code>%s</code> (head <a href='/%s/commit/%s'><code>%s</code></a>)</p>",
		badgeClass(pr.State), template.HTMLEscapeString(pr.State), template.HTMLEscapeString(pr.HeadRef), template.HTMLEscapeString(pr.BaseRef),
		repo.FullName, pr.HeadSHA, template.HTMLEscapeString(pr.HeadSHA)))
	if strings.TrimSpace(pr.Body) != "" {
		b.WriteString("<div class='card'><pre>" + template.HTMLEscapeString(pr.Body) + "</pre></div>")
	}

	b.WriteString("<div class='card'><h3>Checks &amp; Workflow Runs</h3><ul>")
	for _, run := range prRuns {
		st := run.Conclusion
		if st == "" {
			st = run.Status
		}
		b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> <a href='/%s/actions/runs/%d'>%s (#%d)</a>",
			badgeClass(st), template.HTMLEscapeString(st), repo.FullName, run.ID, template.HTMLEscapeString(run.Name), run.RunNumber))
		if len(run.Jobs) > 0 {
			b.WriteString("<ul>")
			for _, j := range run.Jobs {
				jst := j.Conclusion
				if jst == "" {
					jst = j.Status
				}
				b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> <a href='/%s/actions/runs/%d/jobs/%d'>%s</a></li>",
					badgeClass(jst), template.HTMLEscapeString(jst), repo.FullName, run.ID, j.ID, template.HTMLEscapeString(j.Name)))
			}
			b.WriteString("</ul>")
		}
		b.WriteString("</li>")
	}
	for _, cr := range crs {
		st := cr.Conclusion
		if st == "" {
			st = cr.Status
		}
		b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> <a href='/%s/runs/%d'>%s</a></li>",
			badgeClass(st), template.HTMLEscapeString(st), repo.FullName, cr.ID, template.HTMLEscapeString(cr.Name)))
	}
	if len(prRuns) == 0 && len(crs) == 0 {
		b.WriteString("<li class='muted'>No checks yet</li>")
	}
	b.WriteString("</ul></div>")

	b.WriteString("<div class='card'><h3>Changed Files</h3><ul>")
	for _, line := range strings.Split(strings.TrimSpace(diffOut), "\n") {
		if strings.TrimSpace(line) != "" {
			b.WriteString("<li><code>" + template.HTMLEscapeString(line) + "</code></li>")
		}
	}
	b.WriteString("</ul></div>")

	b.WriteString("<div class='card'><h3>Commits</h3><ul>")
	for _, line := range strings.Split(strings.TrimSpace(commitsOut), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), " ", 2)
		if len(parts) > 0 && parts[0] != "" {
			msg := ""
			if len(parts) == 2 {
				msg = parts[1]
			}
			b.WriteString(fmt.Sprintf("<li><a href='/%s/commit/%s'><code>%s</code></a> %s</li>",
				repo.FullName, template.HTMLEscapeString(parts[0]), template.HTMLEscapeString(parts[0]), template.HTMLEscapeString(msg)))
		}
	}
	b.WriteString("</ul></div>")

	renderGHWebHTML(w, fmt.Sprintf("PR #%d: %s", pr.Number, pr.Title), repo.FullName, b.String())
}

func (g *GitHubServer) handleWebCommit(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	sha := r.PathValue("sha")
	showOut, err := g.gitStdout(repo.BareDir, "show", "--stat", sha)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>Commit <code>%s</code></h1><div class='card'><pre>%s</pre></div>",
		template.HTMLEscapeString(sha), template.HTMLEscapeString(showOut)))
	renderGHWebHTML(w, "Commit "+sha, repo.FullName, b.String())
}

func (g *GitHubServer) handleWebWorkflowRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	runID, _ := strconv.ParseInt(r.PathValue("runId"), 10, 64)
	focusJobID, _ := strconv.ParseInt(r.PathValue("jobId"), 10, 64)
	g.mu.RLock()
	run := g.runs[runID]
	var runCopy ghWorkflowRun
	if run != nil {
		runCopy = *run
		runCopy.Jobs = append([]ghWorkflowJobRecord(nil), run.Jobs...)
	}
	g.mu.RUnlock()
	if run == nil || !strings.EqualFold(run.RepoFull, repo.FullName) {
		http.NotFound(w, r)
		return
	}

	st := runCopy.Conclusion
	if st == "" {
		st = runCopy.Status
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>%s (#%d)</h1><p><span class='badge %s'>%s</span> Event: <code>%s</code> Commit: <a href='/%s/commit/%s'><code>%s</code></a>",
		template.HTMLEscapeString(runCopy.Name), runCopy.RunNumber, badgeClass(st), template.HTMLEscapeString(st),
		template.HTMLEscapeString(runCopy.Event), repo.FullName, runCopy.HeadSHA, template.HTMLEscapeString(runCopy.HeadSHA)))
	if runCopy.PRNumber > 0 {
		b.WriteString(fmt.Sprintf(" PR: <a href='/%s/pull/%d'>#%d</a>", repo.FullName, runCopy.PRNumber, runCopy.PRNumber))
	}
	b.WriteString("</p>")

	for _, j := range runCopy.Jobs {
		if focusJobID > 0 && j.ID != focusJobID {
			continue
		}
		jst := j.Conclusion
		if jst == "" {
			jst = j.Status
		}
		b.WriteString(fmt.Sprintf("<div class='card'><h3><span class='badge %s'>%s</span> <a href='/%s/actions/runs/%d/jobs/%d'>%s</a></h3>",
			badgeClass(jst), template.HTMLEscapeString(jst), repo.FullName, runCopy.ID, j.ID, template.HTMLEscapeString(j.Name)))
		if len(j.Steps) > 0 {
			b.WriteString("<ul>")
			for _, step := range j.Steps {
				sst := step.Conclusion
				if sst == "" {
					sst = step.Status
				}
				b.WriteString(fmt.Sprintf("<li><span class='badge %s'>%s</span> %s</li>",
					badgeClass(sst), template.HTMLEscapeString(sst), template.HTMLEscapeString(step.Name)))
			}
			b.WriteString("</ul>")
		}
		b.WriteString("<h4>Log</h4><pre>" + template.HTMLEscapeString(j.Log) + "</pre></div>")
	}

	renderGHWebHTML(w, fmt.Sprintf("%s #%d", runCopy.Name, runCopy.RunNumber), repo.FullName, b.String())
}

func (g *GitHubServer) handleWebReleases(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	g.mu.RLock()
	rels := append([]*ghRelease(nil), g.releases[strings.ToLower(repo.FullName)]...)
	g.mu.RUnlock()

	var b strings.Builder
	b.WriteString("<h1>Releases</h1>")
	for _, rel := range rels {
		b.WriteString(fmt.Sprintf("<div class='card'><h3><a href='/%s/releases/tag/%s'>%s</a> (%s)</h3>",
			repo.FullName, template.URLQueryEscaper(rel.TagName), template.HTMLEscapeString(rel.TagName), template.HTMLEscapeString(rel.Name)))
		if strings.TrimSpace(rel.Body) != "" {
			b.WriteString("<pre>" + template.HTMLEscapeString(rel.Body) + "</pre>")
		}
		b.WriteString("</div>")
	}
	if len(rels) == 0 {
		b.WriteString("<p class='muted'>No releases yet.</p>")
	}
	renderGHWebHTML(w, "Releases · "+repo.FullName, repo.FullName, b.String())
}

func (g *GitHubServer) handleWebReleaseTag(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	tag := r.PathValue("tag")
	g.mu.RLock()
	var found *ghRelease
	for _, rel := range g.releases[strings.ToLower(repo.FullName)] {
		if rel.TagName == tag {
			cp := *rel
			cp.Assets = append([]ghReleaseAsset(nil), rel.Assets...)
			found = &cp
			break
		}
	}
	g.mu.RUnlock()
	if found == nil {
		http.NotFound(w, r)
		return
	}

	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>%s <span class='muted'>(%s)</span></h1>",
		template.HTMLEscapeString(found.Name), template.HTMLEscapeString(found.TagName)))
	if found.Draft {
		b.WriteString("<span class='badge'>draft</span>")
	}
	if found.Prerelease {
		b.WriteString("<span class='badge'>pre-release</span>")
	}
	if strings.TrimSpace(found.Body) != "" {
		b.WriteString("<div class='card'><h3>Release Notes</h3><pre>" + template.HTMLEscapeString(found.Body) + "</pre></div>")
	}
	b.WriteString("<div class='card'><h3>Assets</h3><ul>")
	for _, a := range found.Assets {
		b.WriteString(fmt.Sprintf("<li><a href='/%s/releases/assets/%d'>%s</a> <span class='muted'>(%d bytes)</span></li>",
			repo.FullName, a.ID, template.HTMLEscapeString(a.Name), a.Size))
	}
	if len(found.Assets) == 0 {
		b.WriteString("<li class='muted'>No assets</li>")
	}
	b.WriteString("</ul></div>")
	renderGHWebHTML(w, found.TagName+" · "+repo.FullName, repo.FullName, b.String())
}

func (g *GitHubServer) handleWebDownloadReleaseAsset(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	assetID, _ := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	g.mu.RLock()
	asset := g.assetByID[assetID]
	var dataCopy []byte
	var name string
	if asset != nil {
		name = asset.Name
		dataCopy = append([]byte(nil), asset.Data...)
	}
	g.mu.RUnlock()
	if asset == nil {
		http.NotFound(w, r)
		return
	}
	_ = repo
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(dataCopy)
}

func (g *GitHubServer) handleWebCheckRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("checkRunId"), 10, 64)
	g.mu.RLock()
	cr := g.checkRuns[strings.ToLower(repo.FullName)][id]
	g.mu.RUnlock()
	if cr == nil {
		http.NotFound(w, r)
		return
	}
	st := cr.Conclusion
	if st == "" {
		st = cr.Status
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<h1>Check: %s</h1><p><span class='badge %s'>%s</span> Commit: <a href='/%s/commit/%s'><code>%s</code></a></p>",
		template.HTMLEscapeString(cr.Name), badgeClass(st), template.HTMLEscapeString(st),
		repo.FullName, cr.HeadSHA, template.HTMLEscapeString(cr.HeadSHA)))
	if cr.DetailsURL != "" {
		b.WriteString(fmt.Sprintf("<p>Details: <a href='%s'>%s</a></p>", template.HTMLEscapeString(cr.DetailsURL), template.HTMLEscapeString(cr.DetailsURL)))
	}
	renderGHWebHTML(w, cr.Name+" · "+repo.FullName, repo.FullName, b.String())
}
