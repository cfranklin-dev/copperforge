package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func TestWorkflowVariablesAndConditions(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/workflows/" + itoa(wf.ID)
	ctx := t.Context()

	// Invalid name and default outside the choices are rejected with the page.
	rec := a.post(base+"/variables", url.Values{"name": {"bad-name"}, "default": {"x"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "letters, digits and underscores") {
		t.Fatalf("bad name: %d", rec.Code)
	}
	rec = a.post(base+"/variables", url.Values{"name": {"mode"}, "default": {"slow"}, "choices": {"quick, full"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "must be one of the choices") {
		t.Fatalf("bad default: %d", rec.Code)
	}
	// Choices without a default: the first choice becomes the default.
	if rec := a.post(base+"/variables", url.Values{"name": {"mode"}, "choices": {"quick, full, quick"}, "description": {"How deep"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post(base+"/variables", url.Values{"name": {"mode"}}); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "already has a variable") {
		t.Fatalf("duplicate: %d", rec.Code)
	}
	vars, _ := e.store.ListVariables(ctx, wf.ID)
	if len(vars) != 1 || vars[0].Default != "quick" || len(vars[0].Choices) != 2 {
		t.Fatalf("vars = %+v", vars)
	}
	page := a.get(base).Body.String()
	for _, want := range []string{`name="var.mode"`, `{{.Vars.mode}}`, "How deep", "Run only if"} {
		if !strings.Contains(page, want) {
			t.Errorf("workflow page missing %q", want)
		}
	}
	if !strings.Contains(a.get(base+"?var="+itoa(vars[0].ID)).Body.String(), "Save variable") {
		t.Error("variable editor not shown")
	}

	// Conditions are validated against variables and earlier steps.
	steps, _ := e.store.ListSteps(ctx, wf.ID)
	review := steps[2]
	form := url.Values{"name": {review.Name}, "agent_id": {itoa(review.AgentID)}, "prompt_template": {review.PromptTemplate + " ({{.Vars.mode}})"}}
	form.Set("condition", `eq .Vars.mood "full"`)
	if rec := a.post(base+"/steps/"+itoa(review.ID), form); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Condition error") {
		t.Fatalf("bad condition: %d %s", rec.Code, rec.Body)
	}
	form.Set("condition", `{{eq .Vars.mode "full"}}`)
	if rec := a.post(base+"/steps/"+itoa(review.ID), form); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("braced condition accepted: %d", rec.Code)
	}
	form.Set("condition", `eq .Vars.mode "full"`)
	if rec := a.post(base+"/steps/"+itoa(review.ID), form); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "if <code>eq .Vars.mode") {
		t.Fatalf("condition: %d %s", rec.Code, rec.Body)
	}

	// Runs: the default skips Review; choosing "full" runs it.
	e.startEngine()
	id := runIDFromLocation(t, a.post(base+"/runs", url.Values{"input": {"x"}}).Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	rs, _ := e.store.ListRunSteps(ctx, id)
	if rs[2].Status != store.StepSkipped || rs[2].SkipReason == "" {
		t.Fatalf("review: %+v", rs[2])
	}
	if body := a.get("/runs/" + itoa(id)).Body.String(); !strings.Contains(body, "Skipped: condition was false") || !strings.Contains(body, "<code>mode</code>") {
		t.Fatal("run page does not explain the skip or show variables")
	}
	id = runIDFromLocation(t, a.post(base+"/runs", url.Values{"input": {"x"}, "var.mode": {"full"}}).Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	rs, _ = e.store.ListRunSteps(ctx, id)
	if rs[2].Status != store.StepSucceeded || !strings.Contains(rs[2].Prompt, "(full)") {
		t.Fatalf("review with full: %+v", rs[2])
	}
	// A value outside the choices does not start a run.
	if rec := a.post(base+"/runs", url.Values{"var.mode": {"slow"}}); rec.Header().Get("Location") != base {
		t.Fatalf("invalid choice: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// Webhook: variables in the JSON body; unknown names are rejected.
	if err := e.store.SetWebhookEnabled(ctx, wf.ID, true); err != nil {
		t.Fatal(err)
	}
	hdr := map[string]string{"Content-Type": "application/json", "X-AgentFlow-Token": wf.WebhookToken}
	path := "/hooks/workflows/" + itoa(wf.ID)
	if rec := e.do(hookReq(path, `{"input":"x","variables":{"nope":"1"}}`, hdr)); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "nope") {
		t.Fatalf("unknown variable: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(hookReq(path, `{"input":"x","variables":{"mode":["full"]}}`, hdr)); rec.Code != http.StatusBadRequest {
		t.Fatalf("array value: %d %s", rec.Code, rec.Body)
	}
	rec = e.do(hookReq(path, `{"input":"x","variables":{"mode":"full"}}`, hdr))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body)
	}
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID, Limit: 1})
	if runs[0].Variables["mode"] != "full" || runs[0].Trigger != "webhook" {
		t.Fatalf("webhook run: %+v", runs[0])
	}

	// Removing the variable flags the steps that use it.
	if rec := a.post(base+"/variables/"+itoa(vars[0].ID)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if !strings.Contains(a.get(base).Body.String(), "needs attention") {
		t.Fatal("steps using a removed variable are not flagged")
	}
}
