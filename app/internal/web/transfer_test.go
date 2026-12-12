package web

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func lastProjectEvent(t *testing.T, e *testEnv, pid int64) string {
	t.Helper()
	evs, _ := e.store.ListEvents(t.Context(), store.EventFilter{ProjectID: pid})
	if len(evs) == 0 {
		return ""
	}
	return evs[0].Message
}

// TestWorkflowExportImport covers issue #95: export carries steps,
// variables, conditions, approval flags and agents (never webhook tokens),
// sub-workflows travel with their parent, and import maps agents by name,
// creates missing ones, renames taken names and validates everything first.
func TestWorkflowExportImport(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	if _, err := e.store.CreateVariable(ctx, store.Variable{WorkflowID: wf.ID, Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}); err != nil {
		t.Fatal(err)
	}
	special, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Auditor", Model: "claude-sonnet-5-5", Effort: "low", MaxTokens: 8000,
		SystemPrompt: "Audit things.", BaseModules: "core"})
	subID, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Audit", CostCapUSD: 1.5}, []store.Step{
		{Name: "Check", AgentID: special, PromptTemplate: "check {{.Input}}", Condition: `ne .Input ""`}})
	parentID, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Fan out"}, []store.Step{
		{Name: "All", Kind: store.StepWorkflows, SubWorkflows: itoa(subID)}})
	_ = e.store.SetWebhookEnabled(ctx, wf.ID, true)
	_, _ = e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Gated"}, []store.Step{
		{Name: "Ship", AgentID: special, PromptTemplate: "ship", RequiresApproval: true, RepoAccess: store.RepoRead}})

	rec := a.get("/workflows/" + itoa(parentID) + "/export")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), `filename="Fan-out.copperforge.json"`) {
		t.Fatalf("export: %d %v", rec.Code, rec.Header())
	}
	var file exportFile
	if err := json.Unmarshal(rec.Body.Bytes(), &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Workflows) != 2 || file.Workflows[1].Name != "Audit" || file.Workflows[0].Steps[0].SubWorkflows[0] != "Audit" ||
		len(file.Agents) != 1 || file.Agents[0].Name != "Auditor" || file.Agents[0].BaseModules[0] != "core" || file.Workflows[1].CostCapUSD != 1.5 {
		t.Fatalf("single export %+v", file)
	}

	rec = a.get("/projects/" + itoa(p.ID) + "/workflows/export")
	all := rec.Body.String()
	wfFull, _ := e.store.GetWorkflow(ctx, wf.ID)
	if rec.Code != http.StatusOK || strings.Contains(all, wfFull.WebhookToken) || strings.Contains(all, "webhook") {
		t.Fatalf("project export leaks webhook data or failed: %d", rec.Code)
	}
	if !strings.Contains(all, `"name": "mode"`) || !strings.Contains(all, `"condition": `) || !strings.Contains(all, `"name": "Deliver"`) {
		t.Fatalf("project export misses variables, conditions or workflows: %s", all)
	}

	// Import into another project: agents reused by name, sub-workflow IDs
	// resolved to the new workflows, webhooks off with new tokens.
	p2, _ := e.store.CreateProject(ctx, store.Project{Name: "Other", DefaultBranch: "main"})
	rec = a.post("/projects/"+itoa(p2)+"/workflows/import", url.Values{"json": {all}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	if msg := lastProjectEvent(t, e, p2); !strings.Contains(msg, "Imported 4 workflow(s)") || !strings.Contains(msg, "Used existing agents") {
		t.Fatalf("import summary %q", msg)
	}
	got, _ := e.store.ListWorkflows(ctx, p2)
	byName := map[string]store.Workflow{}
	for _, w := range got {
		byName[w.Name] = w
		if w.WebhookEnabled || w.WebhookToken == wfFull.WebhookToken {
			t.Fatalf("imported webhook state %+v", w)
		}
	}
	fan, audit := byName["Fan out"], byName["Audit"]
	fanSteps, _ := e.store.ListSteps(ctx, fan.ID)
	if fan.ID == 0 || audit.ID == 0 || fanSteps[0].SubWorkflows != itoa(audit.ID) || audit.CostCapUSD != 1.5 {
		t.Fatalf("sub-workflow not remapped: %+v / %+v", fanSteps, audit)
	}
	auditSteps, _ := e.store.ListSteps(ctx, audit.ID)
	if auditSteps[0].AgentID != special || auditSteps[0].Condition != `ne .Input ""` {
		t.Fatalf("agent not reused: %+v", auditSteps[0])
	}
	if gs, _ := e.store.ListSteps(ctx, byName["Gated"].ID); len(gs) != 1 || !gs[0].RequiresApproval || gs[0].RepoAccess != store.RepoRead {
		t.Fatalf("approval flag or repository access lost: %+v", gs)
	}
	vars, _ := e.store.ListVariables(ctx, byName[wf.Name].ID)
	if len(vars) != 1 || vars[0].Name != "mode" || len(vars[0].Choices) != 2 {
		t.Fatalf("variables %+v", vars)
	}

	// Again into the same project: names are taken, so they get a suffix;
	// an agent missing here is created from the file.
	agentsBefore, _ := e.store.ListAgents(ctx)
	edited := strings.ReplaceAll(rec2(file), `"Auditor"`, `"Brand New Auditor"`)
	if rec := a.post("/projects/"+itoa(p2)+"/workflows/import", url.Values{"json": {edited}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("second import: %d", rec.Code)
	}
	if msg := lastProjectEvent(t, e, p2); !strings.Contains(msg, "Audit → Audit (imported)") || !strings.Contains(msg, "Created agents: Brand New Auditor") {
		t.Fatalf("second import summary %q", msg)
	}
	agentsAfter, _ := e.store.ListAgents(ctx)
	if len(agentsAfter) != len(agentsBefore)+1 {
		t.Fatalf("agents %d -> %d", len(agentsBefore), len(agentsAfter))
	}
	for _, ag := range agentsAfter {
		if ag.Name == "Brand New Auditor" && (ag.Model != "claude-sonnet-5-5" || ag.SystemPrompt != "Audit things." || ag.ChatEnabled) {
			t.Fatalf("created agent %+v", ag)
		}
	}

	// Invalid files import nothing.
	count := func() int { w, _ := e.store.ListWorkflows(ctx, p2); return len(w) }
	before := count()
	agentCount := len(agentsAfter)
	mutate := func(fn func(f *exportFile)) string {
		var c exportFile
		_ = json.Unmarshal([]byte(rec2(file)), &c)
		fn(&c)
		return rec2(c)
	}
	bad := []string{
		`not json`,
		`{"format": "something-else", "version": 1, "workflows": []}`,
		mutate(func(f *exportFile) { f.Workflows[1].Steps[0].PromptTemplate = `check {{step "Later"}}` }),
		mutate(func(f *exportFile) { f.Workflows[0].Steps[0].Kind = "shell" }),
		mutate(func(f *exportFile) { f.Workflows[1].Steps[0].Agent = "Ghost" }),
		mutate(func(f *exportFile) { f.Workflows[1].Steps[0].RepoAccess = "root" }),
		mutate(func(f *exportFile) { f.Workflows[0].Steps[0].SubWorkflows = []string{"Nope"} }),
		mutate(func(f *exportFile) {
			f.Agents[0].Name, f.Workflows[1].Steps[0].Agent, f.Agents[0].Model = "New One", "New One", "gpt 4"
		}),
		mutate(func(f *exportFile) {
			f.Agents[0].Name, f.Workflows[1].Steps[0].Agent, f.Agents[0].BaseModules = "New One", "New One", []string{"evil"}
		}),
		mutate(func(f *exportFile) { f.Workflows[1].Steps[0].RequiresApproval = true }), // sub-workflows cannot require approval
		mutate(func(f *exportFile) { f.Workflows[1].Variables = []exportVariable{{Name: "bad name"}} }),
	}
	for i, b := range bad {
		a.post("/projects/"+itoa(p2)+"/workflows/import", url.Values{"json": {b}})
		if count() != before {
			t.Fatalf("bad file %d imported something", i)
		}
		if ags, _ := e.store.ListAgents(ctx); len(ags) != agentCount {
			t.Fatalf("bad file %d created an agent", i)
		}
	}

	// Multipart upload works too.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf_token", a.csrf)
	fw, _ := mw.CreateFormFile("file", "flow.json")
	_, _ = fw.Write([]byte(rec2(file)))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/projects/"+itoa(p2)+"/workflows/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(a.cookie)
	if rec := e.do(req); rec.Code != http.StatusSeeOther || count() != before+2 {
		t.Fatalf("multipart import: %d, %d workflows", rec.Code, count())
	}
}

func rec2(f exportFile) string {
	b, _ := json.MarshalIndent(f, "", "  ")
	return string(b)
}
