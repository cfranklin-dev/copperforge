package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
)

// TestCloseTicketStepClosesTicket checks issue #36 end to end: a workflow
// with a close-ticket step, started by a ticket, closes that ticket with the
// rendered note, which the submitter sees on the portal.
func TestCloseTicketStepClosesTicket(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix bug"},
		[]store.Step{{Name: "Fix", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	if err != nil {
		t.Fatal(err)
	}

	// The step form accepts the new type without an agent or a note template.
	if rec := a.post("/workflows/"+itoa(wid)+"/steps", url.Values{"name": {"Close"}, "kind": {"close_ticket"},
		"prompt_template": {`Ticket {{.Run.TicketID}} fixed in run {{.Run.ID}}{{with .Run.MergeCommit}} ({{.}}){{end}}.`}}); rec.Code >= 400 {
		t.Fatalf("add close-ticket step: %d %s", rec.Code, rec.Body)
	}
	steps, _ := e.store.ListSteps(ctx, wid)
	if len(steps) != 2 || !steps[1].IsCloseTicket() || steps[1].AgentID != 0 {
		t.Fatalf("steps = %+v", steps)
	}
	if body := a.get("/workflows/" + itoa(wid)).Body.String(); !strings.Contains(body, "close ticket") {
		t.Fatal("workflow page does not label the close-ticket step")
	}

	if rec := a.post("/projects/"+itoa(pid)+"/ticket-triggers", url.Values{"workflow_bug": {itoa(wid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save triggers: %d", rec.Code)
	}
	if rec := a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "project": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create user: %d", rec.Code)
	}
	u := e.userLogin("alice", userPassword)
	e.startEngine()
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Checkout broken"},
		"body": {"500 on pay"}, "type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("submit: %d", rec.Code)
	}
	tickets, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid})
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wid})
	if len(tickets) != 1 || len(runs) != 1 {
		t.Fatalf("tickets %d, runs %d", len(tickets), len(runs))
	}
	tk := tickets[0]
	e.waitRun(runs[0].ID, "succeeded")
	if run, _ := e.store.GetRun(ctx, runs[0].ID); run.TicketID != tk.ID {
		t.Fatalf("run ticket = %d, want %d", run.TicketID, tk.ID)
	}
	// Issue #161: the step resolves the ticket; the submitter confirms.
	if got, _ := e.store.GetTicket(ctx, tk.ID); got.Status != "resolved" || got.ResolvedAt == nil {
		t.Fatalf("ticket status = %q", got.Status)
	}
	comments, _ := e.store.ListTicketComments(ctx, tk.ID)
	want := "Ticket " + itoa(tk.ID) + " fixed in run " + itoa(runs[0].ID) + "."
	if len(comments) != 1 || comments[0].Author != "Copperforge" || !strings.HasPrefix(comments[0].Body, want) {
		t.Fatalf("comments = %+v", comments)
	}
	if body := u.get("/portal/tickets/" + itoa(tk.ID)).Body.String(); !strings.Contains(body, want) {
		t.Fatal("portal does not show the closing note")
	}

	if body := u.get("/portal/tickets/" + itoa(tk.ID)).Body.String(); strings.Contains(body, "/runs/") {
		t.Fatal("portal links the run")
	}
	events, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 50})
	logged := false
	for _, ev := range events {
		logged = logged || (ev.Kind == "ticket.resolved" && strings.Contains(ev.Message, "run #"+itoa(runs[0].ID)))
	}
	if !logged {
		t.Fatal("closing not logged with the run")
	}

	portal := u.get("/portal/tickets/" + itoa(tk.ID)).Body.String()
	if !strings.Contains(portal, "Is this fixed?") || !strings.Contains(portal, `action="/portal/tickets/`+itoa(tk.ID)+`/confirm"`) ||
		!strings.Contains(portal, "closes by itself") {
		t.Fatal("portal does not ask the submitter to confirm")
	}
	if admin := a.get("/tickets/" + itoa(tk.ID)).Body.String(); !strings.Contains(admin, "Waiting for confirmation") {
		t.Fatal("admin page does not say the ticket waits for confirmation")
	}
	confirm := "/portal/tickets/" + itoa(tk.ID) + "/confirm"
	// Without a ticket trigger "not fixed" only reopens the ticket; with one
	// it starts the workflow again (issue #190, TestTicketFollowUp).
	if err := e.store.SetTicketTriggers(ctx, pid, nil); err != nil {
		t.Fatal(err)
	}
	// Not fixed needs a comment, then reopens the ticket.
	if rec := u.post(confirm, url.Values{"fixed": {"no"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("not fixed without a comment: %d", rec.Code)
	}
	if rec := u.post(confirm, url.Values{"fixed": {"no"}, "confirm_comment": {"Still fails on mobile."}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("not fixed: %d", rec.Code)
	}
	if got, _ := e.store.GetTicket(ctx, tk.ID); got.Status != "open" || got.ResolvedAt != nil {
		t.Fatalf("after not fixed: %q", got.Status)
	}
	// Answering an open ticket is refused.
	if rec := u.post(confirm, url.Values{"fixed": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("confirm open ticket: %d", rec.Code)
	}
	if got, _ := e.store.GetTicket(ctx, tk.ID); got.Status != "open" {
		t.Fatalf("confirming an open ticket changed it: %q", got.Status)
	}
	closer := ticketCloser{e.srv}
	if out, err := closer.CloseTicket(ctx, pid, tk.ID, runs[0].ID, "Fixed for mobile."); err != nil || !strings.Contains(out, "confirm") {
		t.Fatalf("resolve again: %q %v", out, err)
	}
	if rec := u.post(confirm, url.Values{"fixed": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("fixed: %d", rec.Code)
	}
	if got, _ := e.store.GetTicket(ctx, tk.ID); got.Status != "closed" {
		t.Fatalf("after fixed: %q", got.Status)
	}

	// An already-closed ticket gets the note and stays closed.
	if out, err := closer.CloseTicket(ctx, pid, tk.ID, runs[0].ID, "Again."); err != nil || !strings.Contains(out, "already closed") {
		t.Fatalf("close again: %q %v", out, err)
	}
	comments, _ = e.store.ListTicketComments(ctx, tk.ID)
	if got, _ := e.store.GetTicket(ctx, tk.ID); got.Status != "closed" || len(comments) != 4 || comments[3].Body != "Again." {
		t.Fatalf("after second close: %q %+v", got.Status, comments)
	}

	// Tickets of other projects are refused.
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Other", DefaultBranch: "main"})
	if _, err := closer.CloseTicket(ctx, other, tk.ID, runs[0].ID, "x"); err == nil {
		t.Fatal("closed a ticket of another project")
	}
}

// TestUnconfirmedTicketsClose checks issue #161: a resolved ticket nobody
// confirms closes after a week with a comment; a ticket without a submitter
// is closed straight away.
func TestUnconfirmedTicketsClose(t *testing.T) {
	e := newTestEnv(t, withPassword)
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	a := e.authed()
	a.post("/users", url.Values{"username": {"bob"}, "password": {userPassword}, "project": {itoa(pid)}})
	users, _ := e.store.ListUsers(ctx)
	tid, _ := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, UserID: users[0].ID, Title: "Bug", Type: "bug", Priority: "normal"})
	closer := ticketCloser{e.srv}
	if _, err := closer.CloseTicket(ctx, pid, tid, 1, "Fixed."); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.closeUnconfirmedTickets(ctx, time.Now()); n != 0 {
		t.Fatalf("closed %d fresh tickets", n)
	}
	if n := e.srv.closeUnconfirmedTickets(ctx, time.Now().Add(ticketConfirmWait+time.Minute)); n != 1 {
		t.Fatalf("closed %d stale tickets", n)
	}
	comments, _ := e.store.ListTicketComments(ctx, tid)
	if got, _ := e.store.GetTicket(ctx, tid); got.Status != "closed" || comments[len(comments)-1].Body != ticketAutoCloseNote {
		t.Fatalf("after a week: %q %+v", got.Status, comments)
	}

	// No submitter: closed at once.
	orphan, _ := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, Title: "Admin bug", Type: "bug", Priority: "normal"})
	if out, err := closer.CloseTicket(ctx, pid, orphan, 1, "Fixed."); err != nil || !strings.Contains(out, "no submitter") {
		t.Fatalf("orphan: %q %v", out, err)
	}
	if got, _ := e.store.GetTicket(ctx, orphan); got.Status != "closed" {
		t.Fatalf("orphan status %q", got.Status)
	}

	// Setting resolved by hand starts the wait too.
	manual, _ := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, UserID: users[0].ID, Title: "Other", Type: "bug", Priority: "normal"})
	if rec := a.post("/tickets/"+itoa(manual), url.Values{"status": {"resolved"}, "priority": {"normal"}, "type": {"bug"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("triage: %d", rec.Code)
	}
	if got, _ := e.store.GetTicket(ctx, manual); got.ResolvedAt == nil {
		t.Fatal("manual resolve has no resolved_at")
	}
}
