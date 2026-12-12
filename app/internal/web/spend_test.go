package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestSpendCapsUI covers issue #92: the workflow form sets a per-run cap,
// the project Cost tab sets the project cap (issue #135), and the run page shows the
// cost so far against the caps.
func TestSpendCapsUI(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/workflows/" + itoa(wf.ID)

	if rec := a.post(base, url.Values{"project_id": {itoa(p.ID)}, "name": {wf.Name}, "cost_cap": {"-3"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("negative cap: %d", rec.Code)
	}
	if rec := a.post(base, url.Values{"project_id": {itoa(p.ID)}, "name": {wf.Name}, "cost_cap": {"$2.505"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save cap: %d %s", rec.Code, rec.Body)
	}
	if got, _ := e.store.GetWorkflow(t.Context(), wf.ID); got.CostCapUSD != 2.51 && got.CostCapUSD != 2.5 {
		t.Fatalf("cap %v", got.CostCapUSD)
	}
	if !strings.Contains(a.get(base+"/edit").Body.String(), `name="cost_cap" inputmode="decimal" value="2.5`) {
		t.Error("edit form does not show the cap")
	}
	if !strings.Contains(a.get(base).Body.String(), "Spend cap:") {
		t.Error("workflow page does not show the cap")
	}

	tab := "/projects/" + itoa(p.ID) + "/cost-cap"
	if rec := a.post(tab, url.Values{"cost_cap": {"abc"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad project cap: %d", rec.Code)
	}
	if rec := a.post(tab, url.Values{"cost_cap": {"40"}, "period": {"day"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "$0.00 of $40.00 today") {
		t.Fatalf("project cap: %d %s", rec.Code, rec.Body)
	} else if rec.Header().Get("HX-Trigger") != "spend-saved" {
		t.Error("saving the cap does not tell the Cost tab's totals to reload")
	}
	if got, _ := e.store.GetProject(t.Context(), p.ID); got.CostCapUSD != 40 || got.CostCapPeriod != "day" {
		t.Fatalf("project cap %+v", got)
	}
	if !strings.Contains(a.get("/projects/"+itoa(p.ID)+"/cost").Body.String(), `id="project-spend"`) {
		t.Error("cost tab has no spend cap card")
	}
	if strings.Contains(a.get("/projects/"+itoa(p.ID)+"/workflows").Body.String(), `id="project-spend"`) {
		t.Error("workflows tab still shows the spend cap card")
	}

	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "ok", StopReason: "end_turn", ServedModel: "claude-opus-5-5", InputTokens: 100_000}, nil // $0.40
	}
	e.startEngine()
	rec := a.post(base+"/runs", url.Values{"input": {"x"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	run := e.waitRun(id, store.RunSucceeded) // three steps: $1.20 of $2.51
	page := a.get("/runs/" + itoa(id)).Body.String()
	if !strings.Contains(page, "Cost $1.20 of $2.5") || !strings.Contains(page, "Project $1.20 of $40.00 today") {
		t.Fatalf("run page cost missing (run %+v)", run)
	}
}
