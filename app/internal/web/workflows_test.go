package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// setupWorkflow creates a project and a workflow "Deliver" of one of the
// legacy shapes (legacyBlueprints), with ordinary agents.
func setupWorkflow(t *testing.T, e *testEnv, _ *authed, shape string) (store.Project, store.Workflow) {
	t.Helper()
	ctx := t.Context()
	pid, err := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go monolith"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Deliver"}, legacySteps(t, e, shape))
	if err != nil {
		t.Fatal(err)
	}
	wf, _ := e.store.GetWorkflow(ctx, id)
	p, _ := e.store.GetProject(ctx, pid)
	return p, wf
}

func TestWorkflowDesigner(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	if wf.StepCount != 3 {
		t.Fatalf("blueprint steps = %d", wf.StepCount)
	}
	base := "/workflows/" + itoa(wf.ID)

	page := a.get(base).Body.String()
	for _, want := range []string{"1. Plan", "2. Implement", "3. Review", "Insert variable"} {
		if !strings.Contains(page, want) {
			t.Errorf("workflow page missing %q", want)
		}
	}
	if !strings.Contains(a.get("/projects/"+itoa(p.ID)+"/workflows").Body.String(), "Deliver") {
		t.Error("project page does not list workflow")
	}

	agents, _ := e.store.ListAgents(t.Context())
	aid := itoa(agents[0].ID)

	// Bad template: references a step that does not run earlier.
	rec := a.post(base+"/steps", url.Values{"name": {"Notes"}, "agent_id": {aid}, "prompt_template": {`{{step "Later"}}`}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "no earlier step named") {
		t.Fatalf("bad template: %d %s", rec.Code, rec.Body)
	}
	// Good step is appended and the fragment is returned.
	rec = a.post(base+"/steps", url.Values{"name": {"Notes"}, "agent_id": {aid}, "prompt_template": {`{{step "Review"}}`}, "requires_approval": {"on"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "4. Notes") || strings.Contains(rec.Body.String(), "<html") {
		t.Fatalf("add step: %d", rec.Code)
	}
	steps, _ := e.store.ListSteps(t.Context(), wf.ID)
	notes := steps[3]
	if !notes.RequiresApproval {
		t.Fatal("approval flag not saved")
	}

	// Moving Notes above Review breaks its template; the UI flags it.
	rec = a.post(base+"/steps/"+itoa(notes.ID)+"/move?dir=up", nil)
	if !strings.Contains(rec.Body.String(), "Template problem") {
		t.Fatalf("expected template problem after move: %s", rec.Body)
	}
	// Editing: open the editor, then save a fixed template.
	if rec := a.get(base + "/steps/" + itoa(notes.ID) + "/edit"); !strings.Contains(rec.Body.String(), "Save step") {
		t.Fatal("editor not rendered")
	}
	rec = a.post(base+"/steps/"+itoa(notes.ID), url.Values{"name": {"Notes"}, "agent_id": {aid}, "prompt_template": {`{{.Previous}}`}})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Template problem") {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post(base+"/steps/"+itoa(notes.ID)+"/delete", nil); !strings.Contains(rec.Body.String(), "3. Review") || strings.Contains(rec.Body.String(), "Notes") {
		t.Fatal("delete did not re-render")
	}
	// Agent in use cannot be deleted.
	planner := steps[0].AgentID
	a.post("/agents/"+itoa(planner)+"/delete", nil)
	if _, err := e.store.GetAgent(t.Context(), planner); err != nil {
		t.Fatal("agent in use was deleted")
	}
}

func TestWorkflowRequiresProject(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if rec := a.get("/workflows/new"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/projects/new" {
		t.Fatalf("status %d loc %q", rec.Code, rec.Header().Get("Location"))
	}
}

// TestCodeCommitBlueprint checks issue #122: a new workflow from the Code →
// Summarize → Commit template uses the built-in Coder (write access) and
// Summarizer, created on demand, and a commit step without an agent.
func TestCodeCommitBlueprint(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	if rec := a.post("/workflows", url.Values{"project_id": {itoa(pid)}, "name": {"Deliver"}, "blueprint": {"code-commit"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var wf store.Workflow
	wfs, _ := e.store.ListWorkflows(ctx, pid)
	for _, w := range wfs {
		if w.Name == "Deliver" {
			wf = w
		}
	}
	steps, err := e.store.ListSteps(ctx, wf.ID)
	if err != nil || len(steps) != 3 {
		t.Fatalf("steps %+v, %v", steps, err)
	}
	coder, _ := e.store.BuiltinAgent(ctx, store.BuiltinCoder)
	sum, _ := e.store.BuiltinAgent(ctx, store.BuiltinSummarizer)
	if steps[0].AgentID != coder.ID || steps[0].RepoAccess != store.RepoWrite || steps[1].AgentID != sum.ID ||
		steps[2].Kind != store.StepCommit || steps[2].AgentID != 0 || coder.ID == 0 || sum.ID == 0 {
		t.Fatalf("unexpected steps: %+v", steps)
	}
	if body := a.get("/workflows/" + itoa(wf.ID)).Body.String(); strings.Contains(body, "Template problem") {
		t.Fatalf("workflow page reports problems")
	}
	// The old blueprints are gone.
	if rec := a.post("/workflows", url.Values{"project_id": {itoa(pid)}, "name": {"Old"}, "blueprint": {"plan-implement-review"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("old blueprint: %d", rec.Code)
	}
}
