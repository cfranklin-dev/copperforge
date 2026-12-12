package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// importTestPlan is an analysis with one fit problem; round 1 asks a
// question, later rounds ask none.
func importTestPlan(questions string) string {
	return `{"summary":"A guest book written in Go.","stack":"Go 1.27, SQLite",
"fit":[{"issue":"Listens on 127.0.0.1 only.","proposal":"Listen on 0.0.0.0:8080 from PORT."}],
"rework":["Add a Dockerfile","Add /healthz"],"test_command":"go test ./...","health_path":"/healthz",
"questions":` + questions + `,
"containers":{"summary":"The Go app on port 8080.","template":{"postgres":0,"volumes":[{"name":"data"}],
"services":[{"name":"app","preset":"app","source":"build","image":"","context":".","dockerfile":"Dockerfile","command":[],"ports":[{"container":8080,"public":true,"primary":true}],
"mounts":[{"kind":"volume","source":"data","target":"/data","read_only":false}],"env":[],"env_file":true,"database":false,"depends_on":[]}]}}}`
}

func (e *testEnv) waitImportPhase(id int64, phase string) store.ProjectImport {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		imp, err := e.store.GetImport(context.Background(), id)
		if err == nil && imp.Phase == phase {
			return imp
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("import of project %d is %q (%s), want %q", id, imp.Phase, imp.AnalysisError, phase)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestImportWizard covers issue #170 end to end: the import locks the
// project, Opus analyzes it in question rounds, the confirmed settings
// start the Import run, whose import_verify deploys the commit to dev,
// and only a verified run branch is merged before Confirm imported
// unlocks the project.
func TestImportWizard(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	e.srv.deployer.Nodes = &webNodes{s: e.srv}
	e.srv.deployer.Poll = time.Millisecond
	e.startEngine()

	var mu sync.Mutex
	var analyses []llm.Request
	var verified []llm.ToolResult
	hold := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == deploy.ReviewModel:
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.OutputSchema != nil && req.Model.ID == importModel:
			mu.Lock()
			analyses = append(analyses, req)
			n := len(analyses)
			mu.Unlock()
			if n == 1 {
				<-hold // the page is checked while the analysis runs
			}
			qs := `[]`
			if n == 1 {
				qs = `[{"label":"Keep SQLite?","type":"choice","help":"Yes is recommended.","options":["Yes","Move to PostgreSQL"],"required":true}]`
			}
			return llm.Result{Text: importTestPlan(qs), StopReason: "end_turn", InputTokens: 500, OutputTokens: 200}, nil
		case req.RunTool != nil && strings.Contains(req.System, "You import an existing software project"):
			names := map[string]bool{}
			for _, tl := range req.Tools {
				names[tl.Name] = true
			}
			if !names[profile.VerifyTool] {
				t.Errorf("the Import step lacks %s: %v", profile.VerifyTool, names)
			}
			if !strings.Contains(req.Prompt, "Listens on 127.0.0.1 only. → Listen on 0.0.0.0:8080") || !strings.Contains(req.Prompt, "Keep SQLite?") {
				t.Errorf("Import input lacks the plan or answers:\n%s", req.Prompt)
			}
			req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"Dockerfile","content":"FROM scratch\n"}`)})
			r := req.RunTool(ctx, llm.ToolCall{Name: profile.VerifyTool, Input: json.RawMessage(`{}`)})
			mu.Lock()
			verified = append(verified, r)
			mu.Unlock()
			return llm.Result{Text: "Reworked and verified.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}

	// A held run of the project waits while the import is locked.
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Book"}})
	if rec.Code != http.StatusSeeOther || !strings.HasSuffix(rec.Header().Get("Location"), "/import") {
		t.Fatalf("import: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	page := rec.Header().Get("Location")
	ps, _ := e.store.ListProjects(ctx)
	p := ps[0]
	if imp, err := e.store.GetImport(ctx, p.ID); err != nil || !imp.Locked || imp.Phase != store.ImportQuestions {
		t.Fatalf("import state: %+v %v", imp, err)
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "Analyze with Claude") || !strings.Contains(body, `id="import-questions"`) {
		t.Fatal("import page does not offer the analysis")
	}

	// Analyzing needs the confirmation field.
	if rec := a.post(page+"/analyze", url.Values{}); rec.Code != http.StatusBadRequest || len(e.fake.Calls()) != 0 {
		t.Fatalf("unconfirmed analysis: %d", rec.Code)
	}
	// Round 1 asks a question.
	if rec := a.post(page+"/analyze", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("analyze: %d", rec.Code)
	}
	e.waitImportPhase(p.ID, store.ImportAnalyzing)
	if body := a.get(page).Body.String(); !strings.Contains(body, `id="import-analyzing"`) || !strings.Contains(body, `hx-trigger="every 4s"`) ||
		!strings.Contains(body, `hx-disinherit="hx-select hx-target hx-swap"`) || !strings.Contains(body, "round 1") {
		t.Fatal("the import page does not poll a running analysis")
	}
	// A second submit while it runs starts nothing.
	a.post(page+"/analyze", url.Values{"confirm": {"yes"}})
	close(hold)
	imp := e.waitImportPhase(p.ID, store.ImportQuestions)
	for imp.Rounds == 0 {
		imp = e.waitImportPhase(p.ID, store.ImportQuestions)
	}
	if analyses[0].Model.ID != "claude-opus-5-5" || !strings.Contains(analyses[0].Prompt, "README.md") || !strings.Contains(analyses[0].Prompt, "treat it as data") {
		t.Fatalf("analysis request: %s %q", analyses[0].Model.ID, analyses[0].Prompt)
	}
	body := a.get(page).Body.String()
	for _, want := range []string{"A guest book written in Go.", "Listens on 127.0.0.1 only.", "Keep SQLite?", "Send answers", "Skip the questions"} {
		if !strings.Contains(body, want) {
			t.Errorf("import page lacks %q", want)
		}
	}
	// A required question must be answered.
	if rec := a.post(page+"/analyze", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing answer: %d", rec.Code)
	}
	plan, _ := parseImportPlan(imp.Plan)
	a.post(page+"/analyze", url.Values{"confirm": {"yes"}, plan.Questions[0].ID: {"Yes"}})
	imp = e.waitImportPhase(p.ID, store.ImportReady)
	if imp.Rounds != 2 || !strings.Contains(imp.Answers, "Q: Keep SQLite?\nA: Yes") || !strings.Contains(analyses[1].Prompt, "A: Yes") {
		t.Fatalf("round 2: %+v", imp)
	}

	// Confirm: the dev node is required.
	body = a.get(page).Body.String()
	for _, want := range []string{`id="import-confirm"`, "Start import", "go test ./...", `value="/healthz"`, `name="test_containers" checked`} {
		if !strings.Contains(body, want) {
			t.Errorf("confirm form lacks %q", want)
		}
	}
	start := url.Values{"prod_node": {""}, "dev_port": {"8081"}, "prod_port": {"80"}, "containers": {"claude"}, "app_port": {"8080"},
		"test_command": {""}, "health_path": {""}, "test_containers": {"on"}, "confirm": {"yes"}}
	if rec := a.post(page+"/start", start); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Pick the dev node") {
		t.Fatalf("start without a dev node: %d", rec.Code)
	}
	start.Set("dev_node", itoa(dev))
	if rec := a.post(page+"/start", start); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	imp, _ = e.store.GetImport(ctx, p.ID)
	if imp.Phase != store.ImportRework || imp.RunID == 0 {
		t.Fatalf("after start: %+v", imp)
	}
	cfg, _ := e.store.GetDeployConfig(ctx, p.ID)
	if !cfg.Enabled || cfg.DevNodeID != dev || cfg.DevPort != 8081 || !cfg.TestContainers {
		t.Fatalf("deploy config: %+v", cfg)
	}
	e.waitRun(imp.RunID, store.RunSucceeded)
	run := e.waitGit(imp.RunID)
	if run.Trigger != store.TriggerImport {
		t.Fatalf("run trigger %q", run.Trigger)
	}
	if len(verified) != 1 || !strings.Contains(verified[0].Content, "Verdict: PASSED") {
		t.Fatalf("verification: %+v", verified)
	}

	// Review: the verified run branch can be merged.
	body = a.get(page).Body.String()
	imp, _ = e.store.GetImport(ctx, p.ID)
	if imp.Phase != store.ImportReview || !strings.Contains(body, "Approve and merge") || !strings.Contains(body, `id="import-verifications"`) {
		t.Fatalf("review page (phase %s):\n%s", imp.Phase, body)
	}
	if rec := a.post(page+"/merge", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "ok|Merged") {
		t.Fatalf("merge: %d %q", rec.Code, flashOf(rec))
	}
	imp, _ = e.store.GetImport(ctx, p.ID)
	if imp.Phase != store.ImportMerged || imp.MergeCommit == "" || !imp.Locked {
		t.Fatalf("after merge: %+v", imp)
	}
	if rec := a.get(page); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="import-check"`) || !strings.Contains(rec.Body.String(), "Confirm imported") {
		t.Fatalf("merged page: %d", rec.Code)
	}
	if rec := a.post(page+"/confirm", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("confirm: %d", rec.Code)
	}
	if imp, _ = e.store.GetImport(ctx, p.ID); imp.Phase != store.ImportDone || imp.Locked || e.store.ImportLocked(ctx, p.ID) {
		t.Fatalf("after confirm: %+v", imp)
	}
	if rec := a.get(page); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="import-done"`) || strings.Contains(rec.Body.String(), "Abandon import") {
		t.Fatalf("done page: %d", rec.Code)
	}
	if len(analyses) != 2 {
		t.Fatalf("analyses = %d, want 2 (a double submit started another)", len(analyses))
	}
}

// TestImportMergeNeedsPassingVerification: a run branch that changed after
// its verification, or never verified, is not merged.
func TestImportMergeNeedsPassingVerification(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Book"}})
	page := rec.Header().Get("Location")
	ps, _ := e.store.ListProjects(ctx)
	p := ps[0]
	wf, _, _, err := e.srv.ensureInternal(ctx, p.ID, store.GlobalImport, true)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := e.store.CreateImportRun(ctx, wf.ID, "x", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishRun(ctx, runID, store.RunSucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	imp, _ := e.store.GetImport(ctx, p.ID)
	imp.Plan, imp.Phase, imp.RunID = importTestPlan(`[]`), store.ImportReview, runID
	if err := e.store.SaveImport(ctx, imp); err != nil {
		t.Fatal(err)
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "never verified its work") || strings.Contains(body, "Approve and merge into") {
		t.Fatal("an unverified run is offered for merging")
	}
	if rec := a.post(page+"/merge", url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "never verified") {
		t.Fatalf("merge flash = %q", flashOf(rec))
	}
	if _, err := e.store.AddImportVerification(ctx, store.ImportVerification{ProjectID: p.ID, RunID: runID, Commit: "abc", Tests: store.TestsFailed}); err != nil {
		t.Fatal(err)
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "last verification failed") || !strings.Contains(body, "Continue the import") {
		t.Fatal("a failed verification is not reported")
	}
	if imp, _ = e.store.GetImport(ctx, p.ID); imp.Phase != store.ImportReview {
		t.Fatalf("phase = %s", imp.Phase)
	}
}

func TestParseImportPlan(t *testing.T) {
	p, err := parseImportPlan(importTestPlan(`[]`))
	if err != nil || p.Containers == nil || p.TestCommand != "go test ./..." || p.HealthPath != "/healthz" || len(p.Fit) != 1 || len(p.Rework) != 2 {
		t.Fatalf("plan = %+v, %v", p, err)
	}
	for name, bad := range map[string]string{
		"not json":      "nope",
		"unknown field": strings.Replace(importTestPlan(`[]`), `"stack"`, `"extra":1,"stack"`, 1),
		"empty summary": strings.Replace(importTestPlan(`[]`), `A guest book written in Go.`, ` `, 1),
		"trailing":      importTestPlan(`[]`) + "{}",
	} {
		if _, err := parseImportPlan(bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A bad health path is dropped, not fatal.
	if p, err := parseImportPlan(strings.Replace(importTestPlan(`[]`), `"/healthz"`, `"http://evil"`, 1)); err != nil || p.HealthPath != "" {
		t.Fatalf("bad health path: %+v %v", p.HealthPath, err)
	}
}

// importTestNodes runs the import's test commands with scripted exit
// statuses and keeps the repository archives they were given.
type importTestNodes struct {
	*webNodes
	mu       sync.Mutex
	exits    []string // one per test command, in order
	archives [][]byte
	images   []string
}

func (n *importTestNodes) OfferRelease(dep, node int64, data []byte) (nodeproto.Release, func()) {
	if dep >= testArchiveBase {
		n.mu.Lock()
		n.archives = append(n.archives, data)
		n.mu.Unlock()
	}
	return n.webNodes.OfferRelease(dep, node, data)
}

func (n *importTestNodes) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	if req.Script != deploy.TestRunScript {
		return n.webNodes.Exec(ctx, nodeID, req, out)
	}
	n.mu.Lock()
	exit := "0"
	if len(n.exits) > 0 {
		exit, n.exits = n.exits[0], n.exits[1:]
	}
	n.images = append(n.images, req.Args[2])
	n.mu.Unlock()
	o := "pulled\n" + deploy.TestOutputMarker + "\nok example.com/book\n" + deploy.TestExitMarker + exit + "@@\n"
	_, _ = io.WriteString(out, o)
	return nodeproto.AppExecDone{ID: req.ID, Output: o}, nil
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// archiveHas reports whether a gzipped tar holds name with content.
func archiveHas(t *testing.T, data []byte, name, content string) bool {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err != nil {
			return false
		}
		if strings.TrimPrefix(h.Name, "workspace/") == name || path.Base(h.Name) == name {
			b, _ := io.ReadAll(tr)
			if strings.Contains(string(b), content) {
				return true
			}
		}
	}
}

// TestImportVerifyTestsAndHealth: import_verify runs the confirmed test
// command on the reworked tree in an image from the rework's Dockerfile;
// failing tests deploy nothing, a failing health check fails the
// verification, and only the last passing one makes the run mergeable.
// A test command without test containers, or a health path on a node
// without a known address, is refused at Start.
func TestImportVerifyTestsAndHealth(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	noIP, _ := approvedNode(t, e, "dev-0", store.NodeDev)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	n, _ := e.store.CreateNode(ctx, store.NodeSettings{Name: "dev-1", Role: store.NodeDev, Docker: true, Firewall: true}, "tok-dev-1")
	if _, err := e.store.EnrollNode(ctx, store.Enrollment{Token: "tok-dev-1", PublicKey: nodeproto.EncodePublicKey(pub), Hostname: "dev-1", IP: "10.0.0.20", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ApproveNode(ctx, n.ID, nodeproto.EncodePublicKey(pub)); err != nil {
		t.Fatal(err)
	}
	nodes := &importTestNodes{webNodes: &webNodes{s: e.srv}, exits: []string{"1", "0", "0"}}
	e.srv.deployer.Nodes = nodes
	e.srv.deployer.Poll = time.Millisecond
	e.srv.deployer.VerifyWait = 20 * time.Millisecond
	var hmu sync.Mutex
	health, healthURLs := []int{503, 503, 503}, []string{}
	e.srv.deployer.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		hmu.Lock()
		defer hmu.Unlock()
		healthURLs = append(healthURLs, r.URL.String())
		return &http.Response{StatusCode: health[0], Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	e.startEngine()

	var vmu sync.Mutex
	var verified []llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == deploy.ReviewModel:
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.RunTool != nil && strings.Contains(req.System, "You import an existing software project"):
			req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"Dockerfile","content":"FROM golang:1.27 AS build\nFROM gcr.io/distroless/static\n"}`)})
			for i := range 3 {
				if i == 2 {
					hmu.Lock()
					health = []int{200}
					hmu.Unlock()
				}
				r := req.RunTool(ctx, llm.ToolCall{Name: profile.VerifyTool, Input: json.RawMessage(`{}`)})
				vmu.Lock()
				verified = append(verified, r)
				vmu.Unlock()
			}
			return llm.Result{Text: "Verified.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}

	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Book"}})
	page := rec.Header().Get("Location")
	ps, _ := e.store.ListProjects(ctx)
	p := ps[0]
	imp, _ := e.store.GetImport(ctx, p.ID)
	imp.Plan, imp.Phase, imp.Rounds = importTestPlan(`[]`), store.ImportReady, 1
	if err := e.store.SaveImport(ctx, imp); err != nil {
		t.Fatal(err)
	}

	start := url.Values{"dev_node": {itoa(noIP)}, "dev_port": {"8081"}, "prod_port": {"80"}, "containers": {"claude"}, "app_port": {"8080"},
		"test_command": {"go test ./..."}, "health_path": {"/healthz"}, "confirm": {"yes"}}
	rec = a.post(page+"/start", start)
	if body := rec.Body.String(); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(body, "allow test containers, or clear the test command") ||
		!strings.Contains(body, "health check cannot be set") {
		t.Fatalf("start without test containers or node address: %d", rec.Code)
	}
	start.Set("test_containers", "on")
	start.Set("dev_node", itoa(n.ID))
	if rec := a.post(page+"/start", start); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	// A second submit starts nothing more.
	a.post(page+"/start", start)
	imp, _ = e.store.GetImport(ctx, p.ID)
	if cfg, _ := e.store.GetDeployConfig(ctx, p.ID); cfg.DevHealthURL != "http://10.0.0.20:8081/healthz" {
		t.Fatalf("health URL %q", cfg.DevHealthURL)
	}
	e.waitRun(imp.RunID, store.RunSucceeded)
	e.waitGit(imp.RunID)
	if runs, _ := e.store.ListRuns(ctx, store.RunFilter{ProjectID: p.ID}); len(runs) != 1 {
		t.Fatalf("runs = %d, want 1", len(runs))
	}

	if len(verified) != 3 {
		t.Fatalf("verifications: %d", len(verified))
	}
	vs, _ := e.store.ImportVerifications(ctx, p.ID, 10)
	if len(vs) != 3 {
		t.Fatalf("recorded verifications: %d", len(vs))
	}
	v1, v2, v3 := vs[2], vs[1], vs[0]
	if v1.Tests != store.TestsFailed || v1.DeploymentID != 0 || v1.Passed || !strings.Contains(verified[0].Content, "Tests: FAILED (image golang:1.27)") {
		t.Fatalf("failing tests: %+v\n%s", v1, verified[0].Content)
	}
	if v2.Tests != store.TestsPassed || v2.DeploymentID == 0 || v2.Deploy != store.DeployFailed || v2.Passed {
		t.Fatalf("failing health check: %+v\n%s", v2, verified[1].Content)
	}
	if v3.Tests != store.TestsPassed || !v3.Passed || !strings.Contains(verified[2].Content, "Verdict: PASSED") {
		t.Fatalf("passing: %+v\n%s", v3, verified[2].Content)
	}
	if len(nodes.archives) != 3 || !archiveHas(t, nodes.archives[0], "Dockerfile", "FROM golang:1.27") {
		t.Fatal("the tests did not run on the reworked tree")
	}
	if nodes.images[0] != "golang:1.27" {
		t.Fatalf("test image %q", nodes.images[0])
	}
	if len(healthURLs) == 0 || healthURLs[0] != "http://10.0.0.20:8081/healthz" {
		t.Fatalf("health checks: %v", healthURLs)
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "Approve and merge into") {
		t.Fatal("a run whose last verification passed is not offered for merging")
	}
	// While locked, the Branches tab does not merge the run branch.
	rec = a.post("/projects/"+itoa(p.ID)+"/branches/merge", url.Values{"branch": {"agentflow/run-" + itoa(imp.RunID)}, "confirm": {"yes"}})
	if !strings.Contains(flashOf(rec), "still being imported") {
		t.Fatalf("branches merge while locked: %q", flashOf(rec))
	}
}

// TestImportAnalysisFailureKeepsRounds: a failed analysis is shown and
// does not use up one of the question rounds.
func TestImportAnalysisFailureKeepsRounds(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: `{"summary":`, StopReason: "max_tokens"}, nil
	}
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Book"}})
	page := rec.Header().Get("Location")
	ps, _ := e.store.ListProjects(ctx)
	for range 2 {
		a.post(page+"/analyze", url.Values{"confirm": {"yes"}})
		deadline := time.Now().Add(30 * time.Second)
		for e.srv.imports.running(ps[0].ID) && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	imp := e.waitImportPhase(ps[0].ID, store.ImportQuestions)
	if imp.Rounds != 0 || imp.AnalysisError == "" || imp.Plan != "" {
		t.Fatalf("after failures: %+v", imp)
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "The analysis failed") {
		t.Fatal("the failure is not shown")
	}
}

// TestRunSettled: an import or reconcile waits for its run's branch before
// it offers the result, but not forever.
func TestRunSettled(t *testing.T) {
	end := time.Now()
	before, after := end.Add(-time.Minute), end.Add(time.Second)
	for _, c := range []struct {
		name string
		run  store.Run
		at   time.Duration
		want bool
	}{
		{"running", store.Run{Status: store.RunRunning}, 0, false},
		{"not saved yet", store.Run{Status: store.RunSucceeded, FinishedAt: &end}, time.Minute, false},
		{"saved before a retry", store.Run{Status: store.RunSucceeded, FinishedAt: &end, GitSavedAt: &before}, time.Minute, false},
		{"saved", store.Run{Status: store.RunSucceeded, FinishedAt: &end, GitSavedAt: &after}, time.Second, true},
		{"save lost", store.Run{Status: store.RunSucceeded, FinishedAt: &end}, 4 * time.Minute, true},
		{"failed without output", store.Run{Status: store.RunFailed, FinishedAt: &end}, 11 * time.Second, true},
	} {
		if got := runSettled(c.run, end.Add(c.at)); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
