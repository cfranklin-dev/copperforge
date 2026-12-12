package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestProjectCostTab covers issue #104: the Cost tab prices runs and chat
// at list price, ranks tickets and runs by USD (not tokens), reports
// unpriced usage instead of costing it, and its cap-period figure matches
// the spend cap card.
func TestProjectCostTab(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	finish := func(runID int64, model string, in int64) {
		t.Helper()
		steps, _ := e.store.ListRunSteps(ctx, runID)
		_ = e.store.StartRunStep(ctx, steps[0].ID, "p")
		if err := e.store.FinishRunStep(ctx, runID, steps[0].ID, store.StepResult{Status: store.StepSucceeded, Output: "o",
			ServedModel: model, InputTokens: in}); err != nil {
			t.Fatal(err)
		}
	}
	tid, err := e.store.CreateTicket(ctx, store.Ticket{ProjectID: p.ID, Title: "Broken login", Type: "bug", Priority: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	cheap, _ := e.store.CreateRun(ctx, wf.ID, "manual", "x")
	finish(cheap, "claude-haiku-5-5", 1_000_000) // $0.10
	big, _ := e.store.CreateTicketRun(ctx, wf.ID, tid, "x", nil)
	finish(big, "claude-opus-5-5", 100_000) // $0.40
	again, _ := e.store.CreateTicketRun(ctx, wf.ID, tid, "x", nil)
	finish(again, "claude-opus-5-5", 25_000) // $0.10
	odd, _ := e.store.CreateRun(ctx, wf.ID, "webhook", "x")
	finish(odd, "mystery-model", 5000)

	otherPID, _ := e.store.CreateProject(ctx, store.Project{Name: "Other", DefaultBranch: "main"})
	agents, _ := e.store.ListAgents(ctx)
	otherWF, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: otherPID, Name: "O"},
		[]store.Step{{Name: "One", AgentID: agents[0].ID, PromptTemplate: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	foreign, _ := e.store.CreateRun(ctx, otherWF, "manual", "x")
	finish(foreign, "claude-opus-5-5", 1_000_000)

	chatID, _ := e.store.CreateChat(ctx, p.ID, "claude-sonnet-5-5")
	_, replyID, _ := e.store.AddChatTurn(ctx, chatID, p.ID, "claude-sonnet-5-5", "hi")
	if err := e.store.FinishChatMessage(ctx, store.ChatMessage{ID: replyID, Content: "hello", Status: store.ChatDone, InputTokens: 100_000}); err != nil {
		t.Fatal(err)
	} // $0.20

	tab := "/projects/" + itoa(p.ID) + "/cost"
	rec := a.get(tab)
	if rec.Code != http.StatusOK {
		t.Fatalf("cost tab: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`aria-current="page">Cost</a>`,
		`<div class="stat">$0.80</div>`, // runs $0.60 + chat $0.20
		"runs $0.60 · chat $0.20",
		"Runs this month (UTC)</div><div class=\"stat\">$0.60</div>",
		`<a href="/tickets/` + itoa(tid) + `">#` + itoa(tid) + ` Broken login</a>`,
		"<td class=\"num\">2</td>\n      <td class=\"num\">$0.50",
		"1 model call on models without a known price (<code>mystery-model</code>)",
		`href="/runs/` + itoa(odd) + `"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("cost tab lacks %q", want)
		}
	}
	if strings.Contains(body, `href="/runs/`+itoa(foreign)+`"`) {
		t.Error("cost tab lists another project's run")
	}
	runs := body[strings.Index(body, "Most expensive runs"):]
	if i, j := strings.Index(runs, `href="/runs/`+itoa(big)+`"`), strings.Index(runs, `href="/runs/`+itoa(cheap)+`"`); i < 0 || j < 0 || i > j {
		t.Errorf("runs not ranked by cost: opus run at %d, haiku run at %d", i, j)
	}

	// With a daily cap the period figure follows it and matches the spend card.
	if rec := a.post("/projects/"+itoa(p.ID)+"/cost-cap", url.Values{"cost_cap": {"40"}, "period": {"day"}}); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "$0.60 of $40.00 today") {
		t.Fatalf("project cap: %d %s", rec.Code, rec.Body)
	}
	body = a.get(tab).Body.String()
	if !strings.Contains(body, "Runs today (UTC)</div><div class=\"stat\">$0.60</div>") || !strings.Contains(body, "of the $40.00 spend cap") {
		t.Errorf("cap period not shown:\n%s", body)
	}
}

func TestCostMoney(t *testing.T) {
	for v, want := range map[float64]string{0: "$0.00", 0.001: "<$0.01", 0.006: "$0.01", 12.345: "$12.35"} {
		if got := costMoney(v); got != want && !(v == 12.345 && got == "$12.34") {
			t.Errorf("costMoney(%v) = %q, want %q", v, got, want)
		}
	}
}
