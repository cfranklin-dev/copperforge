package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/forge"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestRepoToolsInWorkflow covers the step form's repository access setting
// and the run page's list of staged changes (issue #23).
func TestRepoToolsInWorkflow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/workflows/" + itoa(wf.ID)
	agents, _ := e.store.ListAgents(t.Context())
	aid := itoa(agents[0].ID)

	rec := a.post(base+"/steps", url.Values{"name": {"Edit"}, "agent_id": {aid}, "prompt_template": {"go"}, "repo_access": {"root"}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad access level: %d", rec.Code)
	}
	rec = a.post(base+"/steps", url.Values{"name": {"Edit"}, "agent_id": {aid}, "prompt_template": {"go"}, "repo_access": {"write"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "repo: read &amp; write") {
		t.Fatalf("add step: %d %s", rec.Code, rec.Body)
	}
	steps, _ := e.store.ListSteps(t.Context(), wf.ID)
	if steps[len(steps)-1].RepoAccess != store.RepoWrite {
		t.Fatalf("access not saved: %+v", steps)
	}
	if rec := a.get(base + "/steps/" + itoa(steps[len(steps)-1].ID) + "/edit"); !strings.Contains(rec.Body.String(), `value="write" selected`) {
		t.Fatal("editor does not preselect the access level")
	}

	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.RunTool == nil { // the blueprint's own steps have no repository access
			return llm.Result{Text: "text", StopReason: "end_turn"}, nil
		}
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile,
			Input: json.RawMessage(`{"path":"web/page.html","content":"<script>alert(1)</script>"}`)})
		return llm.Result{Text: "done: " + r.Content, StopReason: "end_turn"}, nil
	}
	e.startEngine()
	runID, err := e.store.CreateRun(t.Context(), wf.ID, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunSucceeded)
	page := a.get("/runs/" + itoa(runID)).Body.String()
	if !strings.Contains(page, "Uncommitted repository changes") || !strings.Contains(page, "web/page.html") ||
		!strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") || strings.Contains(page, "<script>alert") {
		t.Fatalf("run page does not show the escaped change")
	}
}

// TestChatRepoTools checks that a chat about a project can read the
// repository and that its writes land on the chat's own branch.
func TestChatRepoTools(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _ := e.store.CreateProject(context.Background(), store.Project{Name: "Shop", DefaultBranch: "main"})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if len(req.Tools) == 3 { // setup tools only: no project
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"PLAN.md"}`)})
			return llm.Result{Text: "no repository tools: " + r.Content, StopReason: "end_turn"}, nil
		}
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"PLAN.md","content":"# Plan\n"}`)})
		return llm.Result{Text: llm.ActivityLine(r.Summary) + "Wrote the plan.", StopReason: "end_turn"}, nil
	}
	rec := a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "project_id": {itoa(pid)}, "message": {"write a plan"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("send: %d", rec.Code)
	}
	reply := e.waitReply(lastReply(t, e.store).ID)
	if reply.Status != store.ChatDone || !strings.Contains(reply.Content, "wrote PLAN.md") {
		t.Fatalf("reply = %+v", reply)
	}
	c, _ := e.store.LatestChat(context.Background())
	b, err := e.srv.repos.Manager().ReadFile(pid, gitrepo.ChatBranch(c.ID), "PLAN.md")
	if err != nil || string(b) != "# Plan\n" {
		t.Fatalf("chat branch: %q %v", b, err)
	}
	req := e.fake.Calls()[0]
	if len(req.Tools) != 9 || !strings.Contains(req.System, gitrepo.ChatBranch(c.ID)) {
		t.Fatalf("tools %d, system tail %q", len(req.Tools), req.System[len(req.System)-400:])
	}

	// Without a project there are no repository tools.
	a.post("/chat/new", url.Values{"model": {"claude-opus-5-5"}})
	a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "message": {"hi"}})
	if r := e.waitReply(lastReply(t, e.store).ID); !strings.Contains(r.Content, "no repository tools: error") {
		t.Fatalf("no-project reply = %q", r.Content)
	}
}

// TestChatForgeTools checks that a chat about a project whose remote is on
// a Gitea-style forge can read its issues with the project's token, even
// when Copperforge's copy of the repository cannot be fetched (issue #24).
func TestChatForgeTools(t *testing.T) {
	var auth string
	forgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/acme/shop/issues" {
			http.NotFound(w, r) // includes git's own requests: the clone fails
			return
		}
		auth = r.Header.Get("Authorization")
		fmt.Fprint(w, `[{"number":5,"title":"Slow search","state":"open","user":{"login":"ann"}}]`)
	}))
	defer forgeSrv.Close()

	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", RepoURL: forgeSrv.URL + "/acme/shop.git"})
	if err := e.store.SetProjectToken(ctx, pid, "tok-forge"); err != nil {
		t.Fatal(err)
	}
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		r := req.RunTool(ctx, llm.ToolCall{Name: forge.ListIssues, Input: json.RawMessage(`{}`)})
		return llm.Result{Text: r.Content, StopReason: "end_turn"}, nil
	}
	a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "project_id": {itoa(pid)}, "message": {"what is open?"}})
	reply := e.waitReply(lastReply(t, e.store).ID)
	if reply.Status != store.ChatDone || !strings.Contains(reply.Content, "#5 [open] Slow search") {
		t.Fatalf("reply = %+v", reply)
	}
	if auth != "token tok-forge" {
		t.Errorf("authorization %q", auth)
	}
	req := e.fake.Calls()[0]
	if len(req.Tools) != 3+len(forge.Tools()) || !strings.Contains(req.System, "<forge_tools>") || !strings.Contains(req.System, "could not be opened") {
		t.Fatalf("tools %d, system tail %q", len(req.Tools), req.System[len(req.System)-600:])
	}
	if strings.Contains(req.System, "tok-forge") {
		t.Fatal("token in the system prompt")
	}

	// The project page names the forge API.
	if body := a.get("/projects/" + itoa(pid) + "/git").Body.String(); !strings.Contains(body, "Gitea/Forgejo API (acme/shop)") {
		t.Error("project page does not name the forge")
	}
}

// TestCommitStepFlow builds a workflow with a writing step and a commit step
// that needs approval, then runs it end to end with the real repository
// (issue #19).
func TestCommitStepFlow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix"}, nil)
	base := "/workflows/" + itoa(wid)

	if rec := a.post(base+"/steps", url.Values{"name": {"Edit"}, "agent_id": {itoa(aid)}, "prompt_template": {"{{.Input}}"}, "repo_access": {"write"}}); rec.Code != http.StatusOK {
		t.Fatalf("edit step: %d", rec.Code)
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Commit"}, "kind": {"bogus"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad kind: %d", rec.Code)
	}
	rec := a.post(base+"/steps", url.Values{"name": {"Commit"}, "kind": {"commit"}, "prompt_template": {`Fix {{.Input}}`}, "requires_approval": {"on"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `calls no model">commit</span>`) {
		t.Fatalf("commit step: %d %s", rec.Code, rec.Body)
	}
	steps, _ := e.store.ListSteps(ctx, wid)
	if len(steps) != 2 || !steps[1].IsCommit() || steps[1].AgentID != 0 {
		t.Fatalf("steps = %+v", steps)
	}

	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"login.go","content":"package login\n"}`)})
		return llm.Result{Text: r.Summary, StopReason: "end_turn"}, nil
	}
	e.startEngine()
	runID, _ := e.store.CreateRun(ctx, wid, "manual", "login")
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunAwaitingApproval)
	page := a.get("/runs/" + itoa(runID)).Body.String()
	if !strings.Contains(page, "Approval required to commit") || !strings.Contains(page, "login.go") || !strings.Contains(page, "Uncommitted repository changes") {
		t.Fatal("approval page does not show the pending changes")
	}
	if _, err := e.srv.repos.Manager().ReadFile(pid, "agentflow/run-"+itoa(runID), "login.go"); err == nil {
		t.Fatal("committed before approval")
	}
	a.post("/runs/"+itoa(runID)+"/approve", nil)
	e.waitRun(runID, store.RunSucceeded)
	e.waitGit(runID)
	b, err := e.srv.repos.Manager().ReadFile(pid, "agentflow/run-"+itoa(runID), "login.go")
	if err != nil || string(b) != "package login\n" {
		t.Fatalf("run branch: %q %v", b, err)
	}
	page = a.get("/runs/" + itoa(runID)).Body.String()
	if !strings.Contains(page, "Committed repository changes") || strings.Contains(page, "Uncommitted repository changes") {
		t.Fatal("run page does not show the commit")
	}
}
