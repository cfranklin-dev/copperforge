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
	"copperforge/internal/store"
)

// TestBranchesTab checks the Branches tab lists unmerged Copperforge branches,
// merges them only on a confirmed request, refuses conflicts and active
// runs, and never pushes (issue #35).
func TestBranchesTab(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	m := e.srv.repos.Manager()
	p := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	tab := "/projects/" + itoa(pid) + "/branches"

	if body := a.get(tab).Body.String(); !strings.Contains(body, "No local copy of the repository") {
		t.Fatalf("tab before the repository exists: %s", body)
	}
	base, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(branch, path, content string) {
		t.Helper()
		if _, err := m.CommitChanges(ctx, p, branch, base.Commit, []gitrepo.Change{{Path: path, Content: []byte(content)}}, "edit "+path); err != nil {
			t.Fatal(err)
		}
	}
	commit("agentflow/chat-1", "a.txt", "a")
	commit("agentflow/chat-2", "a.txt", "different")
	if _, err := m.Save(ctx, p, gitrepo.Commit{Branch: "agentflow/chat-3", Dir: ".agentflow/runs/3",
		Files: []gitrepo.File{{Name: "README.md", Content: []byte("records")}}, Message: "records"}); err != nil {
		t.Fatal(err)
	}

	body := a.get(tab).Body.String()
	if !strings.Contains(body, "agentflow/chat-1") || !strings.Contains(body, "agentflow/chat-2") || strings.Contains(body, "agentflow/chat-3") ||
		!strings.Contains(body, "only hold run records") || !strings.Contains(body, `name="confirm" value="yes"`) {
		t.Fatalf("branches tab: %s", body)
	}
	if body := a.get(tab + "?all=1").Body.String(); !strings.Contains(body, "agentflow/chat-3") || !strings.Contains(body, "records only") {
		t.Fatal("?all=1 hides the records-only branch")
	}

	// Unconfirmed and non-Copperforge merges are refused.
	if rec := a.post(tab+"/merge", url.Values{"branch": {"agentflow/chat-1"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed merge: %d", rec.Code)
	}
	if rec := a.post(tab+"/merge", url.Values{"branch": {"main"}, "confirm": {"yes"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("merge main: %d", rec.Code)
	}
	if b, _ := m.ReadFile(pid, "main", "a.txt"); b != nil {
		t.Fatal("refused merge changed main")
	}

	rec := a.post(tab+"/merge", url.Values{"branch": {"agentflow/chat-1"}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "ok|Fast-forwarded agentflow/chat-1 into main") {
		t.Fatalf("merge: %d %q", rec.Code, flashOf(rec))
	}
	if b, _ := m.ReadFile(pid, "main", "a.txt"); string(b) != "a" {
		t.Fatalf("main a.txt = %q", b)
	}
	rec = a.post(tab+"/merge", url.Values{"branch": {"agentflow/chat-2"}, "confirm": {"yes"}})
	if f := flashOf(rec); !strings.HasPrefix(f, "error|") || !strings.Contains(f, "a.txt") {
		t.Fatalf("conflict flash = %q", f)
	}
	if body := a.get(tab).Body.String(); strings.Contains(body, "agentflow/chat-1") || !strings.Contains(body, "agentflow/chat-2") {
		t.Fatal("tab after merge is wrong")
	}

	// An active run's branch cannot be merged yet.
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "W"}, []store.Step{{Name: "C", Kind: store.StepCommit}})
	runID, err := e.store.CreateRun(ctx, wid, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	commit(gitrepo.RunBranch(runID), "b.txt", "b")
	if body := a.get(tab).Body.String(); !strings.Contains(body, "run still active") {
		t.Fatal("tab offers to merge an active run")
	}
	rec = a.post(tab+"/merge", url.Values{"branch": {gitrepo.RunBranch(runID)}, "confirm": {"yes"}})
	if !strings.HasPrefix(flashOf(rec), "warn|") {
		t.Fatalf("active run merge flash = %q", flashOf(rec))
	}

	// No remote: no push section, and the push endpoint refuses.
	if strings.Contains(a.get(tab).Body.String(), "to remote…") {
		t.Fatal("push offered without a remote")
	}
	if rec := a.post(tab+"/push", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed push: %d", rec.Code)
	}
	if rec := a.post(tab+"/push", url.Values{"confirm": {"yes"}}); !strings.HasPrefix(flashOf(rec), "error|Push refused") {
		t.Fatalf("push flash = %q", flashOf(rec))
	}

	// Workflows accept merge steps, which take no agent.
	rec = a.post("/workflows/"+itoa(wid)+"/steps", url.Values{"name": {"Ship"}, "kind": {"merge"}, "agent_id": {"999"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `calls no model">merge</span>`) {
		t.Fatalf("merge step: %d %s", rec.Code, rec.Body)
	}
	steps, _ := e.store.ListSteps(ctx, wid)
	if len(steps) != 2 || !steps[1].IsMerge() || steps[1].AgentID != 0 {
		t.Fatalf("steps: %+v", steps)
	}
}

// TestMergeStepEndToEnd runs write -> commit -> merge with the real
// repository on a project without a remote: the file lands on main, and the
// run branch comes back on the Branches tab with only its run records. The
// run is a ticket's, so a close-ticket step closes it citing the merge
// commit (issue #36).
func TestMergeStepEndToEnd(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix"}, []store.Step{
		{Name: "Edit", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit},
		{Name: "Merge", Kind: store.StepMerge},
		{Name: "Close", Kind: store.StepCloseTicket},
	})
	if err != nil {
		t.Fatal(err)
	}
	ticketID, _ := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, Title: "Login", Type: "bug", Priority: "normal"})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"login.go","content":"package login\n"}`)})
		return llm.Result{Text: r.Summary, StopReason: "end_turn"}, nil
	}
	e.startEngine()
	runID, _ := e.store.CreateTicketRun(ctx, wid, ticketID, "login", nil)
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunSucceeded)
	e.waitGit(runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	if len(steps) != 4 || !strings.Contains(steps[2].Output, "into main") {
		t.Fatalf("merge step: %+v", steps)
	}
	run, _ := e.store.GetRun(ctx, runID)
	if len(run.MergeCommit) != 40 || !strings.Contains(steps[2].Output, run.MergeCommit[:7]) {
		t.Fatalf("merge commit %q not recorded (output %q)", run.MergeCommit, steps[2].Output)
	}
	comments, _ := e.store.ListTicketComments(ctx, ticketID)
	if tk, _ := e.store.GetTicket(ctx, ticketID); tk.Status != "closed" || len(comments) != 1 ||
		!strings.Contains(comments[0].Body, "Merged into main as commit "+run.MergeCommit) {
		t.Fatalf("ticket %q, comments %+v", tk.Status, comments)
	}
	if b, err := e.srv.repos.Manager().ReadFile(pid, "main", "login.go"); err != nil || string(b) != "package login\n" {
		t.Fatalf("main login.go: %q %v", b, err)
	}
	tab := "/projects/" + itoa(pid) + "/branches"
	branch := gitrepo.RunBranch(runID)
	if body := a.get(tab).Body.String(); strings.Contains(body, branch) {
		t.Fatal("records-only run branch shown by default")
	}
	if body := a.get(tab + "?all=1").Body.String(); !strings.Contains(body, branch) || !strings.Contains(body, "records only") {
		t.Fatal("run branch with its records missing from ?all=1")
	}
	events, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 50})
	merged := false
	for _, ev := range events {
		merged = merged || ev.Kind == "git.merged"
		if ev.Kind == "git.merge_failed" {
			t.Fatalf("merge failure logged: %s", ev.Message)
		}
	}
	if !merged {
		t.Fatal("merge not logged")
	}
}
