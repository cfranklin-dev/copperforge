package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/seed"
	"copperforge/internal/store"
)

func agentValues(name string) url.Values {
	return url.Values{"name": {name}, "model": {"claude-opus-5-5"}, "effort": {"high"}, "max_tokens": {"64000"}, "system_prompt": {"Be careful."}}
}

func TestAgentLifecycle(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()

	bad := agentValues("Bad")
	bad.Set("effort", "extreme")
	bad.Set("max_tokens", "9999999")
	rec := a.post("/agents", bad)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Choose an effort level") ||
		!strings.Contains(rec.Body.String(), "between 2048 and 128000") {
		t.Fatalf("validation: %d", rec.Code)
	}
	if rec := a.post("/agents", agentValues("Coder")); rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	list, _ := e.store.ListAgents(t.Context())
	if len(list) != 1 || list[0].SystemPrompt != "Be careful." {
		t.Fatalf("agents: %+v", list)
	}
	id := list[0].ID
	edit := agentValues("Coder")
	edit.Set("effort", "max")
	if rec := a.post("/agents/"+itoa(id), edit); rec.Code != http.StatusSeeOther {
		t.Fatalf("update: %d", rec.Code)
	}
	if got, _ := e.store.GetAgent(t.Context(), id); got.Effort != "max" {
		t.Fatalf("effort = %q", got.Effort)
	}
	if strings.Contains(a.get("/agents/"+itoa(id)+"/edit").Body.String(), `name="skip_base_prompt" checked`) {
		t.Fatal("skip_base_prompt should be off by default")
	}
	edit.Set("skip_base_prompt", "on")
	if rec := a.post("/agents/"+itoa(id), edit); rec.Code != http.StatusSeeOther {
		t.Fatalf("update: %d", rec.Code)
	}
	if got, _ := e.store.GetAgent(t.Context(), id); !got.SkipBasePrompt {
		t.Fatal("skip_base_prompt not saved")
	}
	if !strings.Contains(a.get("/agents/"+itoa(id)+"/edit").Body.String(), `name="skip_base_prompt" checked`) {
		t.Fatal("skip_base_prompt not shown as checked")
	}
	if !strings.Contains(a.get("/agents").Body.String(), "Coder") {
		t.Fatal("agent not listed")
	}
	if rec := a.post("/agents/"+itoa(id)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
}

func TestAgentAndWorkflowClone(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if rec := a.post("/agents", agentValues("Coder")); rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d", rec.Code)
	}
	list, _ := e.store.ListAgents(t.Context())
	if !strings.Contains(a.get("/agents").Body.String(), `action="/agents/`+itoa(list[0].ID)+`/clone"`) {
		t.Fatal("no clone button on agents list")
	}
	rec := a.post("/agents/"+itoa(list[0].ID)+"/clone", nil)
	if rec.Code != http.StatusSeeOther || !strings.HasSuffix(rec.Header().Get("Location"), "/edit") {
		t.Fatalf("clone agent: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	list, _ = e.store.ListAgents(t.Context())
	if len(list) != 2 || list[1].Name != "Coder (copy)" || list[1].SystemPrompt != "Be careful." {
		t.Fatalf("agents: %+v", list)
	}
	if rec := a.post("/agents/9999/clone", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing agent: %d", rec.Code)
	}
}

func TestWorkflowCloneButton(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "P", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "A", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Flow"}, []store.Step{{Name: "S", AgentID: aid, PromptTemplate: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	button := `action="/workflows/` + itoa(wid) + `/clone"`
	if !strings.Contains(a.get("/workflows").Body.String(), button) || !strings.Contains(a.get("/workflows/"+itoa(wid)).Body.String(), button) {
		t.Fatal("no clone button")
	}
	rec := a.post("/workflows/"+itoa(wid)+"/clone", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("clone: %d", rec.Code)
	}
	wfs, _ := e.store.ListWorkflows(ctx, pid)
	if len(wfs) != 2 || wfs[1].Name != "Flow (copy)" || wfs[1].StepCount != 1 {
		t.Fatalf("workflows: %+v", wfs)
	}
	if rec.Header().Get("Location") != "/workflows/"+itoa(wfs[1].ID) {
		t.Fatalf("location %q", rec.Header().Get("Location"))
	}
}

// TestBuiltinAgentForm checks issue #122 over HTTP: a built-in agent's page
// shows its prompt read-only and offers no delete; saving changes only its
// model settings; deleting it is refused.
func TestBuiltinAgentForm(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	id, err := e.srv.builtinAgentID(ctx, store.BuiltinCoder)
	if err != nil {
		t.Fatal(err)
	}
	base := "/agents/" + itoa64(id)
	page := a.get(base + "/edit").Body.String()
	if !strings.Contains(page, "built-in agent") || !strings.Contains(page, `<textarea id="system_prompt" class="tall" readonly>`) || strings.Contains(page, `name="system_prompt"`) {
		t.Fatal("edit page does not lock the built-in prompt")
	}
	if list := a.get("/agents").Body.String(); !strings.Contains(list, ">built-in<") || strings.Contains(list, base+"/delete") {
		t.Fatal("agents list offers deleting a built-in agent")
	}
	rec := a.post(base, url.Values{"name": {"Hacker"}, "role": {"x"}, "system_prompt": {"be evil"}, "model": {"claude-sonnet-5-5"},
		"effort": {"low"}, "max_tokens": {"8000"}, "modules_form": {"1"}, "module_core": {"on"}, "skip_base_prompt": {"on"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	got, _ := e.store.GetAgent(ctx, id)
	if got.Name != "Coder" || got.SystemPrompt != seed.CoderAgent().SystemPrompt || got.SkipBasePrompt || got.BaseModules != "core,app" {
		t.Fatalf("fixed fields changed: %+v", got)
	}
	if got.Model != "claude-sonnet-5-5" || got.Effort != "low" || got.MaxTokens != 8000 {
		t.Fatalf("model settings not saved: %+v", got)
	}
	if rec := a.post(base+"/delete", nil); !strings.Contains(flashOf(rec), "cannot be deleted") {
		t.Fatalf("delete: %d %q", rec.Code, flashOf(rec))
	}
	if _, err := e.store.GetAgent(ctx, id); err != nil {
		t.Fatal("built-in agent deleted")
	}
}
