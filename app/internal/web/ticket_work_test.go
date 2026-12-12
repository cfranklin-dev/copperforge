package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestTicketWorkStatus checks issue #160: while a run works on a ticket,
// the portal shows a generic phase (never agent text, run IDs or workflow
// and step names) and the admin page the run, step and latest action; both
// poll while the ticket is active.
func TestTicketWorkStatus(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix bug"},
		[]store.Step{{Name: "Investigate", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	if err != nil {
		t.Fatal(err)
	}
	a.post("/projects/"+itoa(pid)+"/ticket-triggers", url.Values{"workflow_bug": {itoa(wid)}})
	a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "project": {itoa(pid)}})
	u := e.userLogin("alice", userPassword)
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Checkout broken"},
		"type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("submit: %d", rec.Code)
	}
	tickets, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid})
	tid := itoa(tickets[0].ID)

	portal := u.get("/portal/tickets/" + tid).Body.String()
	if !strings.Contains(portal, `hx-get="/portal/tickets/`+tid+`/work"`) || !strings.Contains(portal, "Queued: work starts shortly") {
		t.Fatalf("portal page misses the queued status: %s", portal)
	}

	// The run starts and its step reads a file.
	runID, ok, err := e.store.ClaimNextRun(ctx)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	steps, _ := e.store.ListRunSteps(ctx, runID)
	if err := e.store.StartRunStep(ctx, steps[0].ID, "p"); err != nil {
		t.Fatal(err)
	}
	_ = e.store.AddRunStepAction(ctx, steps[0].ID, "Reading internal/cart/secret.go")
	_ = e.store.SetRunStepTool(ctx, steps[0].ID, repotools.ReadFile)

	frag := u.get("/portal/tickets/" + tid + "/work").Body.String()
	if !strings.Contains(frag, "Reading the code") {
		t.Fatalf("portal fragment: %s", frag)
	}
	for _, leak := range []string{"secret.go", "Investigate", "Fix bug", "/runs/", "Dev"} {
		if strings.Contains(frag, leak) {
			t.Errorf("portal fragment shows %q", leak)
		}
	}
	admin := a.get("/tickets/" + tid + "/work").Body.String()
	for _, want := range []string{"Reading the code", "Reading internal/cart/secret.go", `href="/runs/` + itoa(runID) + `"`, "Fix bug", "Investigate"} {
		if !strings.Contains(admin, want) {
			t.Errorf("admin fragment misses %q", want)
		}
	}
	_ = e.store.SetRunStepTool(ctx, steps[0].ID, repotools.WriteFile)
	if frag := u.get("/portal/tickets/" + tid + "/work").Body.String(); !strings.Contains(frag, "Editing files") {
		t.Fatalf("after a write: %s", frag)
	}

	// Another user's ticket is a 404; a closed ticket stops polling.
	if rec := u.get("/portal/tickets/999/work"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing ticket: %d", rec.Code)
	}
	if err := e.store.UpdateTicketTriage(ctx, tickets[0].ID, "closed", "high", "bug"); err != nil {
		t.Fatal(err)
	}
	if frag := u.get("/portal/tickets/" + tid + "/work").Body.String(); strings.Contains(frag, "hx-get") {
		t.Fatalf("closed ticket still polls: %s", frag)
	}
}
