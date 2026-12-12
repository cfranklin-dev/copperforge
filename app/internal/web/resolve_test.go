package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// TestMergeConflictResolve checks issue #102 end to end: a run whose merge
// step conflicts opens the conflict popup (reason, what the default branch
// did, each side's diff, a Resolve button); Resolve prepares the merge with
// markers and starts the project's resolver workflow from it; the Merge
// Resolver's edits are committed after approval and merged, and the
// conflicting branch is then merged too. Nothing is pushed.
func TestMergeConflictResolve(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	m := e.srv.repos.Manager()
	gp := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, gp, "agentflow/chat-1", "")
	if err != nil {
		t.Fatal(err)
	}
	// main changes policies.html after the run branch started from the same base.
	if _, err := m.CommitChanges(ctx, gp, "agentflow/chat-1", start.Commit, []gitrepo.Change{{Path: "policies.html", Content: []byte("<p>Privacy</p>\n")}}, "feat: add privacy policy"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, gp, "agentflow/chat-1", ""); err != nil {
		t.Fatal(err)
	}
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Ship"}, []store.Step{{Name: "Merge", Kind: store.StepMerge}})
	runID, _ := e.store.CreateRun(ctx, wid, "manual", "x")
	branch := gitrepo.RunBranch(runID)
	if _, err := m.CommitChanges(ctx, gp, branch, start.Commit, []gitrepo.Change{
		{Path: "policies.html", Content: []byte("<p>Shipping removed</p>\n")}, {Path: "main.py", Content: []byte("x = 1\n")},
	}, "feat: remove shipping policy"); err != nil {
		t.Fatal(err)
	}
	e.startEngine()
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunFailed)

	page := a.get("/runs/" + itoa(runID)).Body.String()
	if !strings.Contains(page, `id="merge-conflict"`) || !strings.Contains(page, "init call me.showModal()") || !strings.Contains(page, "Show the conflict") {
		t.Fatal("run page has no conflict popup")
	}
	pop := a.get("/runs/" + itoa(runID) + "/conflict")
	body := pop.Body.String()
	for _, want := range []string{"merge conflict in policies.html", "policies.html", "feat: add privacy policy", "Privacy", "Shipping removed",
		`action="/projects/` + itoa(pid) + `/branches/resolve"`, `value="` + branch + `"`, `name="csrf_token"`} {
		if !strings.Contains(body, want) {
			t.Errorf("popup lacks %q", want)
		}
	}
	if strings.Contains(body, "main.py") {
		t.Error("popup lists a file without conflict")
	}
	if !strings.Contains(a.get("/projects/"+itoa(pid)+"/branches").Body.String(), "/branches/resolve") {
		t.Error("Branches tab has no Resolve button")
	}

	// Resolve: unconfirmed is refused; confirmed starts the resolver run.
	tab := "/projects/" + itoa(pid) + "/branches"
	if rec := a.post(tab+"/resolve", url.Values{"branch": {branch}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed resolve: %d", rec.Code)
	}
	var wrote string
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"policies.html"}`)})
		wrote = r.Content
		req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"policies.html","content":"<p>Privacy</p>\n"}`)})
		return llm.Result{Text: "fix: resolve merge conflicts with main\n\n- policies.html: kept the privacy policy", FinalText: "fix: resolve merge conflicts with main\n\n- policies.html: kept the privacy policy", StopReason: "end_turn"}, nil
	}
	rec := a.post(tab+"/resolve", url.Values{"branch": {branch}, "confirm": {"yes"}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/runs/") {
		t.Fatalf("resolve: %d %q %q", rec.Code, loc, flashOf(rec))
	}
	rid, _ := pathInt(strings.TrimPrefix(loc, "/runs/"))
	run := e.waitRun(rid, store.RunAwaitingApproval)
	if run.Trigger != store.TriggerResolve || run.RepoBase == "" || run.WorkflowName != seed.ResolveWorkflowName {
		t.Fatalf("resolver run: %+v", run)
	}
	if !strings.Contains(run.Input, "policies.html") || !strings.Contains(run.Input, "feat: remove shipping policy") || !strings.Contains(run.Input, "feat: add privacy policy") {
		t.Fatalf("resolver input: %s", run.Input)
	}
	if !strings.Contains(wrote, "<<<<<<< main") || !strings.Contains(wrote, ">>>>>>> "+branch) {
		t.Fatalf("resolver did not see the markers: %q", wrote)
	}
	// The approval gate shows the diff of the resolved file.
	if page := a.get("/runs/" + itoa(rid)).Body.String(); !strings.Contains(page, "policies.html") {
		t.Fatal("approval page lacks the diff")
	}
	if rec := a.post("/runs/"+itoa(rid)+"/approve", nil); rec.Code >= 400 {
		t.Fatalf("approve: %d", rec.Code)
	}
	e.waitRun(rid, store.RunSucceeded)
	if got := readMain(t, e, pid, "policies.html"); got != "<p>Privacy</p>\n" {
		t.Fatalf("main policies.html = %q", got)
	}
	if got := readMain(t, e, pid, "main.py"); got != "x = 1\n" {
		t.Fatalf("main.py = %q", got)
	}
	if _, err := m.MergeBranch(ctx, gp, branch, ""); err == nil || !strings.Contains(err.Error(), "already merged") {
		t.Fatalf("original branch after resolution: %v", err)
	}
	if body := a.get("/runs/" + itoa(runID) + "/conflict").Body.String(); !strings.Contains(body, "has been merged") {
		t.Fatal("popup after resolution")
	}
	// A second Resolve finds nothing to do, and the workflow is reused.
	if f := flashOf(a.post(tab+"/resolve", url.Values{"branch": {branch}, "confirm": {"yes"}})); !strings.Contains(f, "already merged") {
		t.Fatalf("second resolve flash = %q", f)
	}
	// The resolver is internal (issue #122): one row, not listed, running
	// the built-in profile.
	r, err := e.store.GlobalWorkflow(ctx, pid, store.GlobalResolve)
	if err != nil || r.Name != seed.ResolveWorkflowName {
		t.Fatalf("resolver workflow: %+v %v", r, err)
	}
	if wfs, _ := e.store.ListWorkflows(ctx, pid); len(wfs) != 1 || wfs[0].Name != "Ship" {
		t.Fatalf("listed workflows: %+v", wfs)
	}
	if calls := e.fake.Calls(); len(calls) == 0 || calls[0].Model.ID != "claude-opus-5-5" || !strings.Contains(calls[0].System, "You resolve git merge conflicts") {
		t.Fatal("the resolver step does not use the built-in profile")
	}
}

func readMain(t *testing.T, e *testEnv, pid int64, name string) string {
	t.Helper()
	b, err := e.srv.repos.Manager().ReadFile(pid, "main", name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func pathInt(s string) (int64, bool) {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, s != ""
}

// TestResolveLineByLine checks issue #102's shortcut: when the conflicting
// files changed different lines on each side, Resolve merges the prepared
// line-by-line merge directly and starts no resolver run.
func TestResolveLineByLine(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	m := e.srv.repos.Manager()
	gp := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, gp, "agentflow/chat-1", "")
	if err != nil {
		t.Fatal(err)
	}
	base := "1\n2\n3\n4\n5\n6\n7\n8\n"
	b0, _ := m.CommitChanges(ctx, gp, "agentflow/chat-0", start.Commit, []gitrepo.Change{{Path: "n.txt", Content: []byte(base)}}, "base")
	if _, err := m.MergeBranch(ctx, gp, "agentflow/chat-0", ""); err != nil {
		t.Fatal(err)
	}
	m.CommitChanges(ctx, gp, "agentflow/chat-1", b0.Commit, []gitrepo.Change{{Path: "n.txt", Content: []byte("one\n2\n3\n4\n5\n6\n7\n8\n")}}, "top")
	m.CommitChanges(ctx, gp, "agentflow/chat-2", b0.Commit, []gitrepo.Change{{Path: "n.txt", Content: []byte("1\n2\n3\n4\n5\n6\n7\neight\n")}}, "bottom")
	if _, err := m.MergeBranch(ctx, gp, "agentflow/chat-1", ""); err != nil {
		t.Fatal(err)
	}
	rec := a.post("/projects/"+itoa(pid)+"/branches/resolve", url.Values{"branch": {"agentflow/chat-2"}, "confirm": {"yes"}})
	if f := flashOf(rec); !strings.HasPrefix(f, "ok|agentflow/chat-2 merged into main line by line") {
		t.Fatalf("flash = %q", f)
	}
	if got := readMain(t, e, pid, "n.txt"); got != "one\n2\n3\n4\n5\n6\n7\neight\n" {
		t.Fatalf("main n.txt = %q", got)
	}
	if runs, _ := e.store.ListRuns(ctx, store.RunFilter{}); len(runs) != 0 {
		t.Fatalf("a resolver run was started: %+v", runs)
	}
}
