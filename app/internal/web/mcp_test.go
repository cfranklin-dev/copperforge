package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// mcpClient calls the MCP server with a token.
type mcpClient struct {
	e     *testEnv
	token string
}

func (c mcpClient) post(body string, mutate ...func(*http.Request)) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	for _, m := range mutate {
		m(req)
	}
	return c.e.do(req)
}

// call runs a tool and returns its text and whether it failed.
func (c mcpClient) call(name string, args any) (string, bool) {
	c.e.t.Helper()
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	rec := c.post(string(b))
	var out struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Result.Content) != 1 {
		c.e.t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
	}
	return out.Result.Content[0].Text, out.Result.IsError
}

// ok is call for a tool that must succeed; a JSON result is decoded.
func (c mcpClient) ok(name string, args any) (string, map[string]any) {
	c.e.t.Helper()
	text, failed := c.call(name, args)
	if failed {
		c.e.t.Fatalf("%s: %s", name, text)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	return text, m
}

var mcpTokenRe = regexp.MustCompile(`cfmcp_[A-Za-z0-9_-]+`)

// mcpOn turns the server on and makes a token through the Settings card.
func mcpOn(t *testing.T, e *testEnv, a *authed) mcpClient {
	t.Helper()
	if rec := a.post("/settings/mcp", url.Values{"enabled": {"true"}}); rec.Code != http.StatusOK {
		t.Fatalf("turn on: %d %s", rec.Code, rec.Body)
	}
	rec := a.post("/settings/mcp/tokens", url.Values{"name": {"laptop"}})
	tok := mcpTokenRe.FindString(rec.Body.String())
	if rec.Code != http.StatusOK || tok == "" || !strings.Contains(rec.Body.String(), "claude mcp add --transport http") {
		t.Fatalf("token: %d %s", rec.Code, rec.Body)
	}
	return mcpClient{e, tok}
}

const mcpPing = `{"jsonrpc":"2.0","id":1,"method":"ping"}`

func TestMCPAccess(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	if rec := (mcpClient{e, "cfmcp_x"}).post(mcpPing); rec.Code != http.StatusNotFound {
		t.Fatalf("off by default: %d", rec.Code)
	}
	c := mcpOn(t, e, a)
	if rec := c.post(mcpPing); rec.Code != http.StatusOK {
		t.Fatalf("ping: %d %s", rec.Code, rec.Body)
	}
	if body := a.get("/settings").Body.String(); strings.Contains(body, c.token) || !strings.Contains(body, "laptop") {
		t.Error("Settings must list the token by name and never show it again")
	}
	if rec := (mcpClient{e, c.token + "x"}).post(mcpPing); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong token: %d", rec.Code)
	}
	// A browser session is not a credential here.
	if rec := c.post(mcpPing, func(r *http.Request) { r.Header.Del("Authorization"); r.AddCookie(a.cookie) }); rec.Code != http.StatusUnauthorized {
		t.Errorf("cookie only: %d", rec.Code)
	}
	if rec := c.post(mcpPing, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }); rec.Code != http.StatusForbidden {
		t.Errorf("foreign origin: %d", rec.Code)
	}
	// The token opens nothing but the MCP server.
	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if rec := e.do(req); rec.Code == http.StatusOK {
		t.Error("the token must not open the web UI")
	}

	// A user's token works only while they are an administrator.
	uid, err := e.store.CreateUser(ctx, store.User{Username: "ana", DisplayName: "Ana", Admin: true}, "hash")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateMCPToken(ctx, uid, "ana-pc", hashToken("cfmcp_ana")); err != nil {
		t.Fatal(err)
	}
	ana := mcpClient{e, "cfmcp_ana"}
	if rec := ana.post(mcpPing); rec.Code != http.StatusOK {
		t.Fatalf("admin user: %d", rec.Code)
	}
	u, _ := e.store.GetUser(ctx, uid)
	u.Admin = false
	if err := e.store.UpdateUser(ctx, u, ""); err != nil {
		t.Fatal(err)
	}
	if rec := ana.post(mcpPing); rec.Code != http.StatusUnauthorized {
		t.Errorf("demoted admin: %d", rec.Code)
	}
	if err := e.store.DeleteUser(ctx, uid); err != nil {
		t.Fatal(err)
	}
	tokens, _ := e.store.ListMCPTokens(ctx)
	if len(tokens) != 1 || tokens[0].Name != "laptop" || tokens[0].LastUsedAt == nil {
		t.Fatalf("tokens after deleting the user: %+v", tokens)
	}
	if rec := a.post("/settings/mcp/tokens/"+itoa(tokens[0].ID)+"/revoke", nil); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "laptop") {
		t.Fatalf("revoke: %d", rec.Code)
	}
	if rec := c.post(mcpPing); rec.Code != http.StatusUnauthorized {
		t.Errorf("revoked token: %d", rec.Code)
	}
}

// TestMCPNoSecrets calls every read tool on a project whose secrets are
// recognisable.
func TestMCPNoSecrets(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Use tabs.", RepoURL: "https://git.example.com/org/shop.git"})
	e.srv.seedProjectWorkflows(ctx, pid)
	if _, err := e.store.DB().W.ExecContext(ctx, `UPDATE workflows SET webhook_token = 'CANARY-hook'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.DB().W.ExecContext(ctx, `UPDATE projects SET sync_token = 'CANARY-sync', git_token = 'CANARY-git'`); err != nil {
		t.Fatal(err)
	}
	tid, _ := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, Title: "Broken", Type: "bug", Priority: "high"})
	c := mcpOn(t, e, a)
	// The remote URL finds the project in every spelling.
	for _, ref := range []string{"shop", itoa(pid), "git@git.example.com:org/shop.git", "ssh://git@git.example.com:2222/org/shop", "https://GIT.example.com/org/shop"} {
		text, m := c.ok("get_project", map[string]any{"project": ref})
		if m["context"] != "Use tabs." || !strings.Contains(text, "Quick bug fix") || !strings.Contains(text, "Broken") {
			t.Errorf("%s: %s", ref, text)
		}
		if strings.Contains(text, "CANARY") {
			t.Errorf("a secret reached get_project: %s", text)
		}
	}
	for tool, args := range map[string]map[string]any{"list_projects": {}, "list_tickets": {}, "get_ticket": {"ticket_id": tid}, "list_runs": {}, "list_deployments": {"project": "Shop"}} {
		if text, _ := c.ok(tool, args); strings.Contains(text, "CANARY") {
			t.Errorf("a secret reached %s: %s", tool, text)
		}
	}
	rec := c.post(`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"copperforge://projects/` + itoa(pid) + `"}}`)
	if b := rec.Body.String(); !strings.Contains(b, "Use tabs.") || strings.Contains(b, "CANARY") {
		t.Errorf("resource: %s", b)
	}
	rec = c.post(`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"ticket","arguments":{"ticket_id":"#` + itoa(tid) + `"}}}`)
	if b := rec.Body.String(); !strings.Contains(b, "Work on Copperforge ticket") || strings.Contains(b, "Broken") {
		t.Errorf("ticket prompt (must not carry ticket text): %s", b)
	}
	if text, failed := c.call("get_project", map[string]any{"project": "nope"}); !failed || !strings.Contains(text, "no project matches") {
		t.Errorf("unknown project: %s", text)
	}
	// Every tool is described within the client's limits.
	if len(mcpInstructions) > 4096 {
		t.Errorf("instructions: %d characters", len(mcpInstructions))
	}
	for _, tool := range e.srv.mcpServer("").Tools {
		if tool.Description == "" || len(tool.Description) > 4096 || tool.Title == "" {
			t.Errorf("tool %s: description or title", tool.Name)
		}
	}
}

func TestMCPFilesAndMerge(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "app.py", "print('old')\n")
	c := mcpOn(t, e, a)
	p := map[string]any{"project": "Shop"}
	with := func(kv ...any) map[string]any {
		m := map[string]any{"project": "Shop"}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	type ch = map[string]any
	for _, bad := range []map[string]any{
		with("branch", "../main", "message", "x", "changes", []ch{{"path": "a", "content": "b"}}),
		with("branch", "fix", "message", "", "changes", []ch{{"path": "a", "content": "b"}}),
		with("branch", "fix", "message", "x", "changes", []ch{}),
		with("branch", "fix", "message", "x", "changes", []ch{{"path": "a"}}),
		with("branch", "fix", "message", "x", "changes", []ch{{"path": "../a", "content": "b"}}),
		with("branch", "fix", "message", "x", "changes", []ch{{"path": ".agentflow/a", "content": "b"}}),
		with("branch", "fix", "message", "x", "changes", []ch{{"path": "ok.txt", "content": "b"}, {"path": "app.py", "old_string": "missing", "new_string": "y"}}),
	} {
		if text, failed := c.call("commit_files", bad); !failed {
			t.Errorf("accepted %v: %s", bad, text)
		}
	}
	_, m := c.ok("commit_files", with("branch", "fix", "message", "fix: greet", "changes",
		[]ch{{"path": "app.py", "old_string": "old", "new_string": "new"}, {"path": "docs/a.md", "content": "hi\n"}}))
	if m["branch"] != "agentflow/mcp-fix" {
		t.Fatalf("commit: %v", m)
	}
	if text, _ := c.ok("read_file", with("path", "app.py")); !strings.Contains(text, "old") {
		t.Errorf("dev changed before the merge: %s", text)
	}
	if text, _ := c.ok("read_file", with("path", "app.py", "branch", "agentflow/mcp-fix")); !strings.Contains(text, "new") {
		t.Errorf("branch: %s", text)
	}
	// A second commit builds on the first.
	_, m = c.ok("commit_files", with("branch", "agentflow/mcp-fix", "message", "fix: more", "changes", []ch{{"path": "docs/a.md", "delete": true}}))
	if text, _ := c.ok("get_commit", with("commit", m["commit"])); !strings.Contains(text, "docs/a.md (deleted)") {
		t.Errorf("commit diff: %s", text)
	}
	if text, _ := c.ok("list_branches", p); !strings.Contains(text, "agentflow/mcp-fix") {
		t.Errorf("branches: %s", text)
	}
	if text, failed := c.call("merge_branch", with("branch", "main")); !failed {
		t.Errorf("merged a foreign branch: %s", text)
	}
	if text, _ := c.ok("merge_branch", with("branch", "agentflow/mcp-fix")); !strings.Contains(text, "into main") {
		t.Errorf("merge: %s", text)
	}
	if text, _ := c.ok("search_files", with("pattern", "new")); !strings.Contains(text, "app.py") {
		t.Errorf("search on dev: %s", text)
	}
	if text, failed := c.call("read_file", with("path", "app.py", "branch", "refs/heads/secret")); !failed {
		t.Errorf("free branch name: %s", text)
	}
	// Pushing is off for the project: the button's rule holds.
	if text, failed := c.call("push_dev", p); !failed {
		t.Errorf("push without a remote: %s", text)
	}
	events, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid})
	found := false
	for _, ev := range events {
		found = found || ev.Kind == "git.mcp_commit" && ev.Actor == store.BuiltinAdminName+" via MCP (laptop)"
	}
	if !found {
		t.Errorf("no attributed commit event: %+v", events)
	}
	if _, err := e.srv.repos.ForBranch(ctx, pid, "agentflow/mcp-none"); err != nil {
		t.Errorf("a new mcp branch opens at dev: %v", err)
	}
	if _, err := e.srv.repos.ForBranch(ctx, pid, "agentflow/run-99"); err != gitrepo.ErrBranchNotFound {
		t.Errorf("a missing run branch: %v", err)
	}
}

func TestMCPTicketsAndRuns(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	e.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) {
		return llm.Result{Text: "All done.", StopReason: "end_turn"}, nil
	}
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	ag, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Worker", Model: "claude-opus-5-5", MaxTokens: 1000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Do it"}, []store.Step{
		{Name: "Work", AgentID: ag, PromptTemplate: "{{.Input}}"}, {Name: "Ship", AgentID: ag, PromptTemplate: "ship", RequiresApproval: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateVariable(ctx, store.Variable{WorkflowID: wid, Name: "size", Default: "s", Choices: []string{"s", "m"}}); err != nil {
		t.Fatal(err)
	}
	c := mcpOn(t, e, a)

	if text, failed := c.call("create_ticket", map[string]any{"project": "Shop", "title": "", "type": "nope"}); !failed || !strings.Contains(text, "Title is required") {
		t.Errorf("invalid ticket: %s", text)
	}
	_, m := c.ok("create_ticket", map[string]any{"project": "Shop", "title": "Crash", "body": "It crashes", "type": "bug", "start_work": true})
	tid := int64(m["ticket_id"].(float64))
	if s, _ := m["work_not_started"].(string); !strings.Contains(s, "no ticket trigger") {
		t.Errorf("start without a trigger: %v", m)
	}
	c.ok("update_ticket", map[string]any{"ticket_id": tid, "priority": "urgent"})
	c.ok("comment_ticket", map[string]any{"ticket_id": tid, "body": "Looking at it."})
	text, _ := c.ok("get_ticket", map[string]any{"ticket_id": tid})
	for _, want := range []string{`"priority":"urgent"`, `"status":"open"`, "Looking at it.", "It crashes"} {
		if !strings.Contains(text, want) {
			t.Errorf("ticket lacks %s: %s", want, text)
		}
	}
	if text, failed := c.call("update_ticket", map[string]any{"ticket_id": tid, "status": "nope"}); !failed {
		t.Errorf("bad status: %s", text)
	}
	if text, failed := c.call("update_ticket", map[string]any{"ticket_id": 999}); !failed || !strings.Contains(text, "does not exist") {
		t.Errorf("missing ticket: %s", text)
	}

	if text, failed := c.call("start_run", map[string]any{"project": "Shop", "workflow": "nope", "input": "x"}); !failed || !strings.Contains(text, `"Do it"`) {
		t.Errorf("unknown workflow: %s", text)
	}
	if text, failed := c.call("start_run", map[string]any{"project": "Shop", "workflow": "Do it", "input": "x", "variables": map[string]string{"size": "xl"}}); !failed || !strings.Contains(text, "size") {
		t.Errorf("bad variable: %s", text)
	}
	e.startEngine()
	_, m = c.ok("start_run", map[string]any{"project": "Shop", "workflow": "do it", "input": "build", "variables": map[string]string{"size": "m"}})
	rid := int64(m["run_id"].(float64))
	e.waitRun(rid, store.RunAwaitingApproval)
	if text, _ := c.ok("get_run", map[string]any{"run_id": rid, "include_diff": true}); !strings.Contains(text, "awaiting_approval") || !strings.Contains(text, "All done.") {
		t.Errorf("run: %s", text)
	}
	if text, _ := c.ok("get_run", map[string]any{"run_id": rid, "step": "work"}); !strings.Contains(text, "All done.") {
		t.Errorf("step: %s", text)
	}
	c.ok("approve_run", map[string]any{"run_id": rid})
	e.waitRun(rid, store.RunSucceeded)
	if text, failed := c.call("approve_run", map[string]any{"run_id": rid}); !failed {
		t.Errorf("approved a finished run: %s", text)
	}
	if text, failed := c.call("cancel_run", map[string]any{"run_id": 999}); !failed {
		t.Errorf("canceled a missing run: %s", text)
	}
}

// TestMCPDeployReviewed: a promotion through MCP is reviewed although the
// project skips reviews, and a blocked one stays blocked.
func TestMCPDeployReviewed(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	if _, err := e.store.DB().W.ExecContext(ctx, `UPDATE project_deployments SET skip_review = 1 WHERE project_id = ?`, pid); err != nil {
		t.Fatal(err)
	}
	e.fake.Respond = reviewReply(`{"summary":"Bad.","findings":[{"severity":"high","title":"Hole","location":"a","detail":"b"}]}`)
	c := mcpOn(t, e, a)
	text, _ := c.ok("promote", map[string]any{"project": "Shop"})
	if !strings.Contains(text, "/deployments/") {
		t.Fatalf("promote: %s", text)
	}
	ds, err := e.store.ListDeployments(ctx, pid, 5)
	if err != nil || len(ds) != 1 {
		t.Fatalf("deployments: %v %v", ds, err)
	}
	d := e.waitDeployment(ds[0].ID)
	if d.Trigger != store.TriggerMCP || d.Status != store.DeployBlocked || d.ReviewStatus != store.ReviewBlocked {
		t.Fatalf("deployment: %+v", d)
	}
	if text, _ := c.ok("get_deployment", map[string]any{"deployment_id": d.ID}); !strings.Contains(text, "Hole") || !strings.Contains(text, "ask an administrator") {
		t.Errorf("blocked deployment: %s", text)
	}
}

// TestMCPWaitingDevDeployReviewed: a dev deploy asked for while another
// deployment runs is reviewed when its turn comes, although the project
// skips reviews.
func TestMCPWaitingDevDeployReviewed(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	if _, err := e.store.DB().W.ExecContext(ctx, `UPDATE project_deployments SET skip_review = 1, dev_node_id = ?, dev_port = 8081 WHERE project_id = ?`, dev, pid); err != nil {
		t.Fatal(err)
	}
	e.fake.Respond = reviewReply(`{"summary":"Fine.","findings":[]}`)
	nodes.block = make(chan struct{})
	a.post("/projects/"+itoa(pid)+"/deploy/promote", url.Values{"confirm": {"yes"}})
	running, _ := e.store.ListDeployments(ctx, pid, 1)
	if len(running) != 1 {
		t.Fatal("no running deployment")
	}
	first := running[0].ID
	c := mcpOn(t, e, a)
	text, _ := c.call("deploy_dev", map[string]any{"project": "Shop"})
	if cfg, _ := e.store.GetDeployConfig(ctx, pid); !cfg.DevWanted || !cfg.DevAgent {
		t.Fatalf("not waiting: %s", text)
	}
	close(nodes.block)
	if d := e.waitDeployment(first); d.ReviewStatus != store.ReviewSkipped {
		t.Fatalf("the administrator's deployment: %+v", d)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		ds, _ := e.store.ListDeployments(ctx, pid, 5)
		if len(ds) == 2 && !ds[0].Active() {
			if ds[0].Env != store.EnvDev || ds[0].Trigger != store.TriggerDevAgent || ds[0].ReviewStatus != store.ReviewPassed {
				t.Fatalf("the waiting deployment: %+v", ds[0])
			}
			return
		}
		if time.Now().After(end) {
			t.Fatalf("the waiting deployment did not run: %+v", ds)
		}
	}
}
