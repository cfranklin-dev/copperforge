package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestAgentBaseModules checks issue #53: the agent form chooses base prompt
// modules, and choosing none requires opting out of the base prompt.
func TestAgentBaseModules(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if body := a.get("/agents/new").Body.String(); !strings.Contains(body, `name="module_core" checked`) ||
		!strings.Contains(body, "Copperforge operations") {
		t.Fatal("new agent form lacks the module choice")
	}
	none := agentValues("Bare")
	none.Set("modules_form", "1")
	if rec := a.post("/agents", none); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Choose at least one module") {
		t.Fatalf("no modules: %d", rec.Code)
	}
	v := agentValues("Lean")
	v.Set("modules_form", "1")
	v.Set("module_core", "on")
	v.Set("module_copperforge", "on")
	if rec := a.post("/agents", v); rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	list, _ := e.store.ListAgents(t.Context())
	if len(list) != 1 || list[0].BaseModules != "core,copperforge" {
		t.Fatalf("agents: %+v", list)
	}
	if body := a.get("/agents/" + itoa(list[0].ID) + "/edit").Body.String(); !strings.Contains(body, `name="module_copperforge" checked`) ||
		strings.Contains(body, `name="module_app" checked`) {
		t.Fatal("edit form does not show the saved modules")
	}
}

// TestWorkflowsAndBatchSteps checks the step form for issues #48 and #61.
func TestWorkflowsAndBatchSteps(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	ctx := t.Context()
	agents, _ := e.store.ListAgents(ctx)
	aid := agents[0].ID
	child, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Research"}, []store.Step{{Name: "R", AgentID: aid, PromptTemplate: "r"}})
	gated, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Gated"},
		[]store.Step{{Name: "G", AgentID: aid, PromptTemplate: "g", RequiresApproval: true}})
	base := "/workflows/" + itoa(wf.ID)

	page := a.get(base).Body.String()
	if !strings.Contains(page, `<option value="workflows"`) || !strings.Contains(page, "Research") || !strings.Contains(page, "(unavailable:") {
		t.Fatal("step form lacks the workflows choice")
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Fan"}, "kind": {"workflows"}, "sub_workflows": {itoa(gated)}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "requires approval") {
		t.Fatalf("gated child: %d", rec.Code)
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Fan"}, "kind": {"workflows"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no children: %d", rec.Code)
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Fan"}, "kind": {"workflows"}, "sub_workflows": {itoa(child)}}); rec.Code != http.StatusOK {
		t.Fatalf("workflows step: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Notes"}, "agent_id": {itoa(aid)}, "prompt_template": {"n"}, "batch": {"on"}}); rec.Code != http.StatusOK {
		t.Fatalf("batch step: %d", rec.Code)
	}
	if rec := a.post(base+"/steps", url.Values{"name": {"Tools"}, "agent_id": {itoa(aid)}, "prompt_template": {"n"}, "batch": {"on"}, "repo_access": {"read"}}); rec.Code != http.StatusOK {
		t.Fatalf("tool step: %d", rec.Code)
	}
	steps, _ := e.store.ListSteps(ctx, wf.ID)
	fan, notes, tools := steps[3], steps[4], steps[5]
	if !fan.IsWorkflows() || fan.SubWorkflows != itoa(child) || fan.AgentID != 0 || !notes.Batch || tools.Batch {
		t.Fatalf("steps: %+v / %+v / %+v", fan, notes, tools)
	}
	if body := a.get(base).Body.String(); !strings.Contains(body, `title="Runs other workflows of this project in parallel and passes their results on">workflows`) ||
		!strings.Contains(body, ">batch</span>") {
		t.Fatal("step list lacks the new badges")
	}
}

// TestChatHistoryCompaction checks issue #58: a reply that started with a
// compaction block is sent back with it, and the turns it summarises before
// its user turn are dropped.
func TestChatHistoryCompaction(t *testing.T) {
	msgs := []store.ChatMessage{
		{ID: 1, Role: store.ChatRoleUser, Content: "one"},
		{ID: 2, Role: store.ChatRoleAssistant, Content: "r1", Status: store.ChatDone},
		{ID: 3, Role: store.ChatRoleUser, Content: "two"},
		{ID: 4, Role: store.ChatRoleAssistant, Content: "r2", Status: store.ChatDone, Compaction: `{"type":"compaction","content":"s"}`},
		{ID: 5, Role: store.ChatRoleUser, Content: "three"},
		{ID: 6, Role: store.ChatRoleAssistant, Status: store.ChatStreaming},
	}
	got := chatHistory(msgs, 6)
	want := []llm.Message{{Role: "user", Text: "two"}, {Role: "assistant", Text: "r2", Compaction: `{"type":"compaction","content":"s"}`}, {Role: "user", Text: "three"}}
	if len(got) != len(want) {
		t.Fatalf("history %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("turn %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if got := chatHistory(msgs[:4], 99); len(got) != 2 || got[0].Text != "two" || got[1].Compaction == "" {
		t.Fatalf("history ending in the compacted reply: %+v", got)
	}
}
