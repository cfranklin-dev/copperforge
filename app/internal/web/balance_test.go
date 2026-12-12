package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestBalanceTracker covers the navbar API balance estimate (issue #67):
// off by default, set on the Settings page, reduced by priced step and chat
// usage recorded afterwards, and unknown models reported as unpriced.
func TestBalanceTracker(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()

	if body := a.get("/").Body.String(); !strings.Contains(body, `class="nav-balance"`) || !strings.Contains(body, "API balance: not set") {
		t.Fatal("navbar lacks the balance link before a balance is set")
	}
	if rec := a.post("/settings/balance", url.Values{"credit_balance": {"lots"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad balance accepted: %d", rec.Code)
	}
	if rec := a.post("/settings/balance", url.Values{"credit_balance": {"$100"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save balance: %d %s", rec.Code, rec.Body)
	}

	// Usage before the balance was set is not counted; usage after is.
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	runID, err := e.store.CreateRun(ctx, wf.ID, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := e.store.ListRunSteps(ctx, runID)
	_ = e.store.StartRunStep(ctx, steps[0].ID, "p")
	_ = e.store.FinishRunStep(ctx, runID, steps[0].ID, store.StepResult{Status: store.StepSucceeded, Output: "o",
		ServedModel: "claude-opus-5-5", InputTokens: 1_000_000, OutputTokens: 1_000_000}) // $24
	_ = e.store.StartRunStep(ctx, steps[1].ID, "p")
	_ = e.store.FinishRunStep(ctx, runID, steps[1].ID, store.StepResult{Status: store.StepSucceeded, Output: "o",
		ServedModel: "claude-future-9", OutputTokens: 10})
	e.srv.balance.reset()

	body := a.get("/").Body.String()
	if !strings.Contains(body, ">$76.00*</a>") || !strings.Contains(body, "claude-future-9") {
		t.Fatalf("navbar balance wrong: %s", body[strings.Index(body, "nav-balance")-20:][:400])
	}
	settings := a.get("/settings").Body.String()
	if !strings.Contains(settings, "$100.00") || !strings.Contains(settings, "$24.00") {
		t.Fatal("settings page lacks the balance details")
	}

	// Cached between renders, and turned off with an empty value.
	if rec := a.post("/settings/balance", url.Values{"credit_balance": {""}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("clear balance: %d", rec.Code)
	}
	if body := a.get("/").Body.String(); !strings.Contains(body, "API balance: not set") {
		t.Fatal("balance still shown after clearing")
	}
}
