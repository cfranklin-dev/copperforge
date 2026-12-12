package web

import (
	"net/http"
	"strings"
	"testing"
)

// TestAgentsAtWorkBubbles checks that the project page's "Agents at work"
// card shows each running agent with its latest action summary, escaped,
// and that the card polls its own fragment endpoint (issue #63).
func TestAgentsAtWorkBubbles(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/projects/" + itoa(p.ID)

	runID, err := e.store.CreateRun(ctx, wf.ID, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.store.ClaimNextRun(ctx); err != nil {
		t.Fatal(err)
	}
	steps, _ := e.store.ListRunSteps(ctx, runID)
	_ = e.store.StartRunStep(ctx, steps[0].ID, "p")
	if body := a.get(base + "/agents").Body.String(); !strings.Contains(body, "Getting started") {
		t.Fatalf("no placeholder before the first action: %s", body)
	}
	_ = e.store.AddRunStepAction(ctx, steps[0].ID, "Reading <script>x</script> the plan.")

	rec := a.get(base + "/agents")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "<html") {
		t.Fatalf("fragment: %d", rec.Code)
	}
	if !strings.Contains(body, `class="agent-bubble"`) || !strings.Contains(body, "<strong>Planner</strong>") ||
		!strings.Contains(body, "Reading &lt;script&gt;x&lt;/script&gt; the plan.") || strings.Contains(body, "<script>x") {
		t.Fatalf("bubble missing or unescaped: %s", body)
	}
	if !strings.Contains(body, `hx-get="`+base+`/agents"`) || !strings.Contains(body, `hx-disinherit="hx-select hx-target hx-swap"`) ||
		!strings.Contains(body, "every 3s") {
		t.Fatalf("card does not poll: %s", body)
	}
	if page := a.get(base).Body.String(); !strings.Contains(page, `id="agents-at-work"`) || !strings.Contains(page, "the plan.") {
		t.Fatal("project page lacks the agents card")
	}
}
