package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestRerunFromHere covers the run page link and form of issue #94.
func TestRerunFromHere(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	if _, err := e.store.CreateVariable(t.Context(), store.Variable{WorkflowID: wf.ID, Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}); err != nil {
		t.Fatal(err)
	}
	e.startEngine()
	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"Add search"}})
	src := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(src, store.RunSucceeded)
	steps, _ := e.store.ListRunSteps(t.Context(), src)

	page := a.get("/runs/" + itoa(src)).Body.String()
	if strings.Count(page, "Rerun from here") != 3 {
		t.Fatalf("expected a rerun link per step")
	}
	form := "/runs/" + itoa(src) + "/steps/" + itoa(steps[2].ID) + "/rerun"
	body := a.get(form).Body.String()
	if !strings.Contains(body, "Rerun from step 3. Review") || !strings.Contains(body, steps[2].Prompt[:20]) || !strings.Contains(body, `name="var.mode"`) {
		t.Fatalf("rerun form: %s", body)
	}
	if rec := a.post(form, url.Values{"mode": {"edited"}, "prompt": {"  "}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty prompt: %d", rec.Code)
	}
	if rec := a.post(form, url.Values{"mode": {"template"}, "var.mode": {"bogus"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad variable: %d", rec.Code)
	}
	rec = a.post(form, url.Values{"mode": {"edited"}, "prompt": {"Review only the tests."}, "var.mode": {"full"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("rerun: %d %s", rec.Code, rec.Body)
	}
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	run := e.waitRun(id, store.RunSucceeded)
	if run.RerunOf != src || run.Variables["mode"] != "full" {
		t.Fatalf("rerun %+v", run)
	}
	page = a.get("/runs/" + itoa(id)).Body.String()
	for _, want := range []string{"Rerun of <a href=\"/runs/" + itoa(src), ">copied<", "edited prompt", "Review only the tests."} {
		if !strings.Contains(page, want) {
			t.Errorf("rerun page missing %q", want)
		}
	}
	// A finished rerun can itself be rerun.
	if !strings.Contains(page, "Rerun from here") {
		t.Error("finished rerun offers no rerun")
	}
}
