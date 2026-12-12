package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// releaseNodes keeps the release archives sent to the node.
type releaseNodes struct {
	*webNodes
	rmu      sync.Mutex
	releases [][]byte
}

func (n *releaseNodes) OfferRelease(dep, node int64, data []byte) (nodeproto.Release, func()) {
	n.rmu.Lock()
	n.releases = append(n.releases, data)
	n.rmu.Unlock()
	return n.webNodes.OfferRelease(dep, node, data)
}

// reconcileEnv is a project with a repository and containers, an admin and
// a model that answers the analysis and the rework.
type reconcileEnv struct {
	*testEnv
	a     *authed
	p     store.Project
	page  string
	nodes *releaseNodes
	cur   compose.Template

	mu       sync.Mutex
	analyses []llm.Request
	reworks  []llm.Request
	verified []llm.ToolResult
}

func newReconcileEnv(t *testing.T, devNode bool) *reconcileEnv {
	t.Helper()
	ctx := context.Background()
	e := &reconcileEnv{testEnv: newTestEnv(t, withPassword, withAPIKey)}
	e.a = e.authed()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Book", DefaultBranch: "main", Context: "A guest book."})
	commitToMain(t, e.testEnv, pid, "agentflow/chat-9", "main.go", "package main\n")
	e.p, _ = e.store.GetProject(ctx, pid)
	e.page = "/projects/" + itoa(pid) + "/reconcile"
	if rec := e.a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	e.nodes = &releaseNodes{webNodes: &webNodes{s: e.srv}}
	e.srv.deployer.Nodes = e.nodes
	e.srv.deployer.Poll = time.Millisecond
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.ProjectID, cfg.Target, cfg.Enabled, cfg.BlockOn, cfg.ProdBranch = pid, store.TargetNode, true, store.BlockMedium, store.DefaultProdBranch
	if devNode {
		cfg.DevNodeID, _ = approvedNode(t, e.testEnv, "dev-1", store.NodeDev)
	}
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	var err error
	if e.cur, err = compose.AddPreset(compose.Template{}, compose.PresetApp, compose.PresetOptions{AppPort: 3000, ProdPort: 80, DevPort: 8081}); err != nil {
		t.Fatal(err)
	}
	setTemplate(t, e.testEnv, pid, e.cur)
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == deploy.ReviewModel:
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.OutputSchema != nil && req.Model.ID == importModel:
			e.mu.Lock()
			e.analyses = append(e.analyses, req)
			e.mu.Unlock()
			return llm.Result{Text: importTestPlan(`[]`), StopReason: "end_turn", InputTokens: 5, OutputTokens: 5}, nil
		case req.RunTool != nil && strings.Contains(req.System, "You reconcile an existing Copperforge project"):
			req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"Dockerfile","content":"FROM scratch\n"}`)})
			var r llm.ToolResult
			for _, tl := range req.Tools {
				if tl.Name == profile.VerifyTool {
					r = req.RunTool(ctx, llm.ToolCall{Name: profile.VerifyTool, Input: json.RawMessage(`{}`)})
				}
			}
			e.mu.Lock()
			e.reworks, e.verified = append(e.reworks, req), append(e.verified, r)
			e.mu.Unlock()
			return llm.Result{Text: "chore: reconcile with Copperforge\n\nReworked.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	return e
}

// toReview walks the reconcile to its review phase.
func (e *reconcileEnv) toReview(t *testing.T) store.ProjectImport {
	t.Helper()
	if rec := e.a.post(e.page, url.Values{"confirm": {"yes"}, "scope": {"full"}, "notes": {"Keep the API."}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("begin: %d %s", rec.Code, rec.Body)
	}
	e.waitImportPhase(e.p.ID, store.ImportReady)
	rec := e.a.post(e.page+"/start", url.Values{"containers": {"proposal"}, "dev_port": {"8081"}, "prod_port": {"80"}, "test_command": {""}, "health_path": {""}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	imp, _ := e.store.GetImport(context.Background(), e.p.ID)
	if imp.Phase != store.ImportRework || imp.RunID == 0 {
		t.Fatalf("after start: %+v %s", imp, flashOf(rec))
	}
	e.waitRun(imp.RunID, store.RunSucceeded)
	e.waitGit(imp.RunID)
	e.a.get(e.page)
	return e.waitImportPhase(e.p.ID, store.ImportReview)
}

func (e *reconcileEnv) decide(action, part string, extra ...string) string {
	f := url.Values{"confirm": {"yes"}, "part": {part}}
	for _, x := range extra {
		f.Set(x, "yes")
	}
	return flashOf(e.a.post(e.page+"/parts/"+action, f))
}

func (e *reconcileEnv) onMain(t *testing.T, path string) string {
	t.Helper()
	b, err := e.srv.repos.Manager().ReadFile(e.p.ID, "main", path)
	if err != nil {
		return ""
	}
	return string(b)
}

// TestReconcile covers issue #178 end to end: the project is held, the
// proposed containers are tried on dev without touching the project's own,
// and accepting both merges the branch, saves the template and unlocks.
func TestReconcile(t *testing.T) {
	e := newReconcileEnv(t, true)
	ctx := context.Background()
	if body := e.a.get(e.page).Body.String(); !strings.Contains(body, `id="reconcile-begin"`) {
		t.Fatal("no start form")
	}
	if rec := e.a.post(e.page, url.Values{}); rec.Code != http.StatusBadRequest || e.store.ImportLocked(ctx, e.p.ID) {
		t.Fatalf("unconfirmed start: %d", rec.Code)
	}
	imp := e.toReview(t)

	an := e.analyses[0]
	for _, want := range []string{"Scope: full", "Keep the API.", `"container":3000`, "treat it as data"} {
		if !strings.Contains(an.Prompt, want) {
			t.Errorf("analysis prompt lacks %q", want)
		}
	}
	if !strings.Contains(an.System, "A guest book.") {
		t.Error("analysis lacks the project context")
	}
	if in := e.reworks[0].Prompt; !strings.Contains(in, "# Reconcile Book") || !strings.Contains(in, "Full restructure") || !strings.Contains(in, "Keep the API.") {
		t.Errorf("rework input:\n%s", in)
	}
	if !strings.Contains(e.verified[0].Content, "Verdict: PASSED") {
		t.Fatalf("verification: %s", e.verified[0].Content)
	}
	// The trial ran the proposal (port 8080); the project's own template
	// (port 3000) and its dev branch are untouched.
	if !archiveHas(t, e.nodes.releases[0], "compose.dev.yaml", "8080") && !archiveHas(t, e.nodes.releases[0], "compose.yaml", "8080") {
		t.Error("the trial deployment does not carry the proposed containers")
	}
	if cur, _ := e.store.GetContainerTemplate(ctx, e.p.ID); cur.Spec.JSON() != e.cur.JSON() || e.onMain(t, "Dockerfile") != "" {
		t.Fatal("the live project changed before anything was accepted")
	}

	// Held while it is unfinished.
	base := "/projects/" + itoa(e.p.ID)
	for _, path := range []string{"/deploy/promote", "/branches/merge", "/branches/revert", "/docker/compile", "/docker/proposals/" + itoa(imp.ProposalID) + "/accept"} {
		rec := e.a.post(base+path, url.Values{"confirm": {"yes"}})
		if !strings.Contains(flashOf(rec), "being reconciled") || !strings.HasSuffix(rec.Header().Get("Location"), "/reconcile") {
			t.Errorf("%s while reconciling: %d %q", path, rec.Code, flashOf(rec))
		}
	}
	if body := e.a.get(base + "/branches").Body.String(); !strings.Contains(body, "Open the reconcile") {
		t.Error("no banner")
	}
	if rec := e.a.get(base + "/import"); !strings.HasSuffix(rec.Header().Get("Location"), "/reconcile") {
		t.Error("the import page of a reconcile does not lead to it")
	}

	body := e.a.get(e.page).Body.String()
	for _, want := range []string{"Accept both", "Accept the changes", "Accept the containers", "Dockerfile", "nobody tested", `id="import-verifications"`} {
		if !strings.Contains(body, want) {
			t.Errorf("review lacks %q", want)
		}
	}
	if strings.Contains(body, ".agentflow/") {
		t.Error("the diff shows run records")
	}
	if f := e.decide("accept", "both"); !strings.HasPrefix(f, "ok|Merged the changes") || !strings.Contains(f, "unlocked") {
		t.Fatalf("accept: %q", f)
	}
	imp, _ = e.store.GetImport(ctx, e.p.ID)
	if imp.Locked || imp.Phase != store.ImportDone || imp.CodeState != store.PartAccepted || imp.TemplateState != store.PartAccepted {
		t.Fatalf("after accepting: %+v", imp)
	}
	cur, _ := e.store.GetContainerTemplate(ctx, e.p.ID)
	if _, port, _ := cur.Spec.Primary(); port.Container != 8080 || port.Prod != 80 || port.Dev != 8081 {
		t.Fatalf("template after accepting: %s", cur.Spec.JSON())
	}
	if e.onMain(t, "Dockerfile") == "" || !strings.Contains(e.onMain(t, compose.ProdFile), "8080") {
		t.Fatalf("main lacks the rework or the compose files:\n%s\n%s", e.onMain(t, "Dockerfile"), e.onMain(t, compose.ProdFile))
	}
	if pr, _ := e.store.GetTemplateProposal(ctx, e.p.ID, imp.ProposalID); pr.Status != store.ProposalAccepted {
		t.Fatalf("proposal %s", pr.Status)
	}
	if body := e.a.get(e.page).Body.String(); !strings.Contains(body, `id="reconcile-done"`) || !strings.Contains(body, "Reconcile again") {
		t.Fatal("finished page")
	}
}

// TestReconcileParts: one part can be accepted and the other rejected, and
// the first acceptance does not block the second decision.
func TestReconcileParts(t *testing.T) {
	e := newReconcileEnv(t, true)
	ctx := context.Background()
	e.toReview(t)
	if f := e.decide("accept", "template"); !strings.Contains(f, "Decide the repository changes next") {
		t.Fatalf("accept the containers: %q", f)
	}
	if !e.store.ReconcileLocked(ctx, e.p.ID) || e.onMain(t, "Dockerfile") != "" {
		t.Fatal("accepting the containers finished the reconcile or merged the code")
	}
	if rec := e.a.post(e.page+"/continue", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther || len(e.reworks) != 1 {
		t.Fatal("continued after a decision")
	}
	if body := e.a.get(e.page).Body.String(); strings.Contains(body, "Nothing can be accepted yet") || strings.Contains(body, "Accept both") {
		t.Fatal("the other part cannot be decided on its own")
	}
	if f := e.decide("accept", "code"); !strings.Contains(f, "unlocked") || e.onMain(t, "Dockerfile") == "" {
		t.Fatalf("accept the code: %q", f)
	}
}

// TestReconcileGate: without a passing verification of what is accepted, or
// when dev moved, nothing can be accepted; discarding unlocks and puts the
// dev branch back on the dev node.
func TestReconcileGate(t *testing.T) {
	e := newReconcileEnv(t, true)
	ctx := context.Background()
	imp := e.toReview(t)
	if _, err := e.store.AddImportVerification(ctx, store.ImportVerification{ProjectID: e.p.ID, RunID: imp.RunID, Commit: "abc", Tests: store.TestsFailed}); err != nil {
		t.Fatal(err)
	}
	if f := e.decide("accept", "both"); !strings.Contains(f, "last verification failed") {
		t.Fatalf("accepted a failed rework: %q", f)
	}
	last, _ := e.store.ImportVerifications(ctx, e.p.ID, 2)
	pass := last[1]
	pass.ProposalID++ // verified with other containers
	_, _ = e.store.AddImportVerification(ctx, pass)
	if f := e.decide("accept", "template"); !strings.Contains(f, "containers changed after") {
		t.Fatalf("accepted unverified containers: %q", f)
	}
	pass.ProposalID--
	_, _ = e.store.AddImportVerification(ctx, pass)
	commitToMain(t, e.testEnv, e.p.ID, "agentflow/run-99", "other.txt", "x\n")
	if f := e.decide("accept", "code"); !strings.Contains(f, "main changed since") {
		t.Fatalf("accepted on a moved branch: %q", f)
	}
	if rec := e.a.post(e.page+"/discard", url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "unlocked") || e.store.ImportLocked(ctx, e.p.ID) {
		t.Fatalf("discard: %q", flashOf(rec))
	}
	if pr, _ := e.store.GetTemplateProposal(ctx, e.p.ID, imp.ProposalID); pr.Status != store.ProposalRejected {
		t.Fatalf("proposal %s", pr.Status)
	}
	tip, _ := e.srv.repos.Manager().DefaultTip(e.p.ID, "main")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if d, err := e.store.LastDeployed(ctx, e.p.ID, store.EnvDev); err == nil && d.Commit == tip && d.TrialTemplate == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the dev node was left on the discarded trial")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestReconcileWithoutDevNode: nothing is tested, so accepting needs the
// untested confirmation.
func TestReconcileWithoutDevNode(t *testing.T) {
	e := newReconcileEnv(t, false)
	e.toReview(t)
	if len(e.nodes.releases) != 0 {
		t.Fatal("deployed without a dev node")
	}
	if body := e.a.get(e.page).Body.String(); !strings.Contains(body, `name="untested"`) || !strings.Contains(body, "not deployed or tested") {
		t.Fatal("no untested warning")
	}
	if f := e.decide("accept", "both"); !strings.Contains(f, "untested") || e.onMain(t, "Dockerfile") != "" {
		t.Fatalf("accepted without the confirmation: %q", f)
	}
	if f := e.decide("accept", "both", "untested"); !strings.HasPrefix(f, "ok|") || e.onMain(t, "Dockerfile") == "" {
		t.Fatalf("accept: %q", f)
	}
}

// TestReconcileTemplate: what the analysis cannot express or must not
// change is kept from the current template.
func TestReconcileTemplate(t *testing.T) {
	cur := compose.Template{Postgres: 16, Volumes: []compose.Volume{{Name: "data", Legacy: true}}, Networks: []compose.Network{{Name: "back"}},
		Services: []compose.Service{{Name: "app", Source: compose.SourceBuild, Context: ".", Dockerfile: "Dockerfile", Restart: "always", MemoryMB: 256, Networks: []string{"back"},
			Ports: []compose.Port{{Container: 3000, Public: true, Primary: true, Prod: 80, Dev: 8081}, {Container: 9000, Public: true, Prod: 9000, Dev: 9001}},
			Env:   []compose.EnvVar{{Key: "MODE", Value: "a", Scope: compose.ScopeDev}, {Key: "MODE", Value: "b", Scope: compose.ScopeProd}, {Key: "OLD", Value: "1"}}}}}
	proposed := compose.Template{Postgres: 17, Volumes: []compose.Volume{{Name: "data"}},
		Services: []compose.Service{{Name: "app", Source: compose.SourceBuild, Context: ".", Dockerfile: "Dockerfile",
			Ports:  []compose.Port{{Container: 8080, Public: true, Primary: true}},
			Mounts: []compose.Mount{{Kind: compose.MountVolume, Source: "data", Target: "/data"}},
			Env:    []compose.EnvVar{{Key: "MODE", Value: "c"}, {Key: "NEW", Value: "2"}}}}}
	got, err := reconcileTemplate(&cur, proposed, 8081, 80)
	if err != nil {
		t.Fatal(err)
	}
	sv := got.Services[0]
	if got.Postgres != 16 || !got.Volumes[0].Legacy || len(got.Networks) != 1 || sv.Restart != "always" || sv.MemoryMB != 256 || len(sv.Networks) != 1 {
		t.Fatalf("template: %s", got.JSON())
	}
	if len(sv.Ports) != 2 || sv.Ports[0].Container != 8080 || sv.Ports[0].Prod != 80 || sv.Ports[1].Container != 9000 || sv.Ports[1].Dev != 9001 {
		t.Fatalf("ports: %+v", sv.Ports)
	}
	if j := got.JSON(); strings.Contains(j, `"c"`) || strings.Contains(j, "OLD") || !strings.Contains(j, "NEW") || !strings.Contains(j, `"b"`) {
		t.Fatalf("env: %s", j)
	}
}

// TestReconcileHoldsSync: a push from elsewhere is not pulled while the
// project is being reconciled.
func TestReconcileHoldsSync(t *testing.T) {
	e := newReconcileEnv(t, false)
	ctx := context.Background()
	p := e.p
	p.RepoURL, p.GitPush = "https://git.example.invalid/x/y.git", true
	if err := e.store.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetProjectAutoSync(ctx, p.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := e.store.StartReconcile(ctx, p.ID, store.ReconcileMinimal, ""); err != nil {
		t.Fatal(err)
	}
	tok, _ := e.store.ProjectSyncToken(ctx, p.ID)
	req, _ := http.NewRequest(http.MethodPost, "/hooks/projects/"+itoa(p.ID)+"/push", strings.NewReader(`{"ref":"refs/heads/main"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	if rec := e.do(req); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), "held") {
		t.Fatalf("push while reconciling: %d %s", rec.Code, rec.Body)
	}
}

// TestReconcileRunProposal: containers the run proposes are neither
// deployed nor accepted until the administrator continues with them.
func TestReconcileRunProposal(t *testing.T) {
	e := newReconcileEnv(t, true)
	ctx := context.Background()
	base, proposed := e.fake.Respond, false
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.RunTool != nil && !proposed && strings.Contains(req.System, "You reconcile an existing Copperforge project") {
			proposed = true
			r := req.RunTool(ctx, llm.ToolCall{Name: proposeTemplateTool, Input: json.RawMessage(`{"summary":"Listen on 7777.","template":{"services":[{"name":"app","source":"build","context":".","dockerfile":"Dockerfile","ports":[{"container":7777,"public":true,"primary":true,"prod":80,"dev":8099}]}]}}`)})
			if r.IsError {
				t.Errorf("propose: %s", r.Content)
			}
		}
		return base(ctx, req)
	}
	imp := e.toReview(t)
	uses := func(n int) bool {
		return archiveHas(t, e.nodes.releases[n], "compose.dev.yaml", "7777") || archiveHas(t, e.nodes.releases[n], "compose.yaml", "7777")
	}
	if uses(0) {
		t.Fatal("the run's own proposal was deployed")
	}
	sug, err := e.store.ReconcileRunProposal(ctx, imp)
	if err != nil {
		t.Fatal(err)
	}
	if body := e.a.get(e.page).Body.String(); !strings.Contains(body, "Listen on 7777.") || !strings.Contains(body, `name="adopt"`) {
		t.Fatal("the run's proposal is not offered")
	}
	if f := flashOf(e.a.post(e.page+"/continue", url.Values{"confirm": {"yes"}, "adopt": {"999"}})); !strings.Contains(f, "no longer") {
		t.Fatalf("adopted an unknown proposal: %q", f)
	}
	rec := e.a.post(e.page+"/continue", url.Values{"confirm": {"yes"}, "adopt": {itoa64(sug.ID)}})
	next, _ := e.store.GetImport(ctx, e.p.ID)
	if next.ProposalID != sug.ID || next.RunID == imp.RunID {
		t.Fatalf("after continuing: %+v %q", next, flashOf(rec))
	}
	e.waitRun(next.RunID, store.RunSucceeded)
	e.waitGit(next.RunID)
	if !uses(len(e.nodes.releases) - 1) {
		t.Fatal("the adopted containers were not deployed")
	}
	if old, _ := e.store.GetTemplateProposal(ctx, e.p.ID, imp.ProposalID); old.Status != store.ProposalRejected {
		t.Fatalf("replaced proposal is %s", old.Status)
	}
	e.a.get(e.page)
	if f := e.decide("accept", "both"); !strings.HasPrefix(f, "ok|") {
		t.Fatalf("accept: %q", f)
	}
	if e.onMain(t, "Dockerfile") == "" {
		t.Fatal("the first run's work was lost by a continuation without changes of its own")
	}
}

// TestReconcileDiscardDuringTrial: discarding while a trial deployment runs
// cancels the run and still brings the dev branch back to the dev node.
func TestReconcileDiscardDuringTrial(t *testing.T) {
	e := newReconcileEnv(t, true)
	ctx := context.Background()
	block := make(chan struct{})
	e.nodes.mu.Lock()
	e.nodes.block = block
	e.nodes.mu.Unlock()
	e.a.post(e.page, url.Values{"confirm": {"yes"}})
	e.waitImportPhase(e.p.ID, store.ImportReady)
	e.a.post(e.page+"/start", url.Values{"containers": {"proposal"}, "dev_port": {"8081"}, "prod_port": {"80"}, "confirm": {"yes"}})
	imp, _ := e.store.GetImport(ctx, e.p.ID)
	wait := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
		}
	}
	wait("no trial started", func() bool { on, _ := e.store.OnTrial(ctx, imp, "main"); return on })
	if f := flashOf(e.a.post(e.page+"/discard", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "unlocked") {
		t.Fatalf("discard: %q", f)
	}
	close(block)
	e.waitRun(imp.RunID, store.RunCanceled)
	tip, _ := e.srv.repos.Manager().DefaultTip(e.p.ID, "main")
	wait("the dev node was left on the trial", func() bool {
		d, err := e.store.LastDeployed(ctx, e.p.ID, store.EnvDev)
		return err == nil && d.Commit == tip && d.TrialTemplate == ""
	})
}
