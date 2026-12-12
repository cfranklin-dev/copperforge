package web

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestChatCreatesProjectAndWorkflow drives the setup tools from a chat that
// starts without a project (issue #22).
func TestChatCreatesProjectAndWorkflow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	if _, err := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Role: "developer", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000}); err != nil {
		t.Fatal(err)
	}

	var results []llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		call := func(name, input string) llm.ToolResult {
			r := req.RunTool(ctx, llm.ToolCall{Name: name, Input: json.RawMessage(input)})
			results = append(results, r)
			return r
		}
		call(toolListAgents, `{}`)
		// Rejected inputs: credentials in the URL, unknown agent, a step
		// referencing a later step, an unknown variable.
		call(toolCreateProject, `{"name":"Bad","repo_url":"https://u:secret@git.example.com/x.git"}`)
		call(toolCreateProject, `{"name":"Shop","description":"A store","context":"Go + SQLite","git_token":"tok-1","git_push":true}`)
		call(toolCreateProject, `{"name":"shop"}`)
		call(toolCreateWorkflow, `{"name":"Fix","steps":[{"name":"Plan","agent":"Nobody","prompt_template":"x"}]}`)
		call(toolCreateWorkflow, `{"name":"Fix","steps":[{"name":"Plan","agent":"Dev","prompt_template":"{{step \"Build\"}}"},{"name":"Build","agent":"Dev","prompt_template":"x"}]}`)
		call(toolCreateWorkflow, `{"name":"Fix","steps":[{"name":"Plan","agent":"Dev","prompt_template":"{{.Vars.nope}}"}]}`)
		call(toolCreateWorkflow, `{"name":"Fix","description":"Fix a bug","variables":[{"name":"mode","choices":["quick","full"]}],
			"steps":[{"name":"Plan","agent":"dev","prompt_template":"Plan {{.Input}} ({{.Vars.mode}})"},
			{"name":"Implement","agent":"Dev","prompt_template":"{{step \"Plan\"}}","repo_access":"write","condition":"eq .Vars.mode \"full\""},
			{"name":"Commit","type":"commit","prompt_template":"Fix {{.Input}}","requires_approval":true}]}`)
		return llm.Result{Text: "Set up.", StopReason: "end_turn"}, nil
	}
	if rec := a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "message": {"set it up"}}); rec.Code != 200 {
		t.Fatalf("send: %d", rec.Code)
	}
	reply := e.waitReply(lastReply(t, e.store).ID)
	if reply.Status != store.ChatDone || len(results) != 8 {
		t.Fatalf("reply %+v, %d results", reply, len(results))
	}
	if !strings.Contains(results[0].Content, "Dev (developer): claude-opus-5-5") {
		t.Fatalf("list_agents = %q", results[0].Content)
	}
	for i, want := range map[int]string{1: "credentials", 3: "already exists", 4: `no agent named "Nobody"`, 5: "no earlier step", 6: "nope"} {
		if !results[i].IsError || !strings.Contains(results[i].Content, want) {
			t.Errorf("result %d = %+v, want error containing %q", i, results[i], want)
		}
	}
	if results[2].IsError || results[7].IsError {
		t.Fatalf("creation failed: %+v / %+v", results[2], results[7])
	}

	projects, _ := e.store.ListProjects(ctx)
	if len(projects) != 1 || projects[0].Name != "Shop" || projects[0].Context != "Go + SQLite" || projects[0].GitPush || projects[0].GitTokenSet {
		t.Fatalf("projects = %+v", projects)
	}
	c, _ := e.store.LatestChat(ctx)
	if c.ProjectID != projects[0].ID {
		t.Fatal("chat not attached to the new project")
	}
	all, _ := e.store.ListWorkflows(ctx, projects[0].ID)
	var wfs []store.Workflow // the chat's workflow, besides the defaults every new project gets
	for _, w := range all {
		if w.Name == "Fix" {
			wfs = append(wfs, w)
		}
	}
	if len(all) != 3 || len(wfs) != 1 || wfs[0].WebhookEnabled { // Fix and the two quick workflows (Update docs is internal, not listed)
		t.Fatalf("workflows = %+v", all)
	}
	steps, _ := e.store.ListSteps(ctx, wfs[0].ID)
	if len(steps) != 3 || steps[1].RepoAccess != store.RepoWrite || steps[1].Condition == "" || !steps[2].IsCommit() || !steps[2].RequiresApproval {
		t.Fatalf("steps = %+v", steps)
	}
	vars, _ := e.store.ListVariables(ctx, wfs[0].ID)
	if len(vars) != 1 || vars[0].Default != "quick" {
		t.Fatalf("variables = %+v", vars)
	}
	if !strings.Contains(results[7].Content, "/workflows/") {
		t.Fatalf("no page path: %q", results[7].Content)
	}
	evs, _ := e.store.ListEvents(ctx, store.EventFilter{})
	var created int
	for _, ev := range evs {
		if strings.Contains(ev.Message, "created from chat #") {
			created++
		}
	}
	if created != 2 {
		t.Fatalf("%d creation events", created)
	}
	// The workflow is valid and runnable from the start.
	if _, err := e.store.CreateRunWithVars(ctx, wfs[0].ID, "manual", "bug", map[string]string{"mode": "full"}); err != nil {
		t.Fatal(err)
	}
	// The finished reply refreshes the project selector, so the next message
	// (which posts the selector's value) keeps the chat on the new project.
	frag := a.get("/chat/messages/" + itoa(reply.ID)).Body.String()
	want := `<option value="` + itoa(projects[0].ID) + `" selected>Shop</option>`
	if !strings.Contains(frag, `id="chat-project" hx-swap-oob="true"`) || !strings.Contains(frag, want) {
		t.Fatalf("reply fragment does not refresh the selector: %s", frag)
	}
	e.fake.Respond = nil
	a.post("/chat", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-opus-5-5"}, "project_id": {itoa(projects[0].ID)}, "message": {"thanks"}})
	e.waitReply(lastReply(t, e.store).ID)
	if c2, _ := e.store.GetChat(ctx, c.ID); c2.ProjectID != projects[0].ID {
		t.Fatalf("chat project after the next message = %d", c2.ProjectID)
	}
	if req := e.fake.Calls()[0]; !strings.Contains(req.System, "<setup_tools>") || !strings.Contains(req.System, "create_project and create_workflow") {
		t.Fatal("system prompt does not describe the setup tools")
	}
}
