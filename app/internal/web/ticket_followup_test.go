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

// TestTicketFollowUp checks issue #190: "No, it still needs work" starts the
// ticket's workflow again with the submitter's notes, after another round of
// interpreter questions when the project has them on; after the cap only an
// administrator can start it.
func TestTicketFollowUp(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, wid, alice, _ := interpretFixture(t, e)
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: interpretJSON, StopReason: "end_turn", ServedModel: req.Model.ID, InputTokens: 10, OutputTokens: 5}, nil
	}
	tid := submitTicket(t, e, alice, pid, "bug", "Checkout broken")
	if n := len(ticketRuns(t, e, wid)); n != 1 {
		t.Fatalf("runs after submit: %d", n)
	}

	// notFixed resolves the ticket with a note and lets alice refuse the fix.
	notFixed := func(note, comment string) string {
		t.Helper()
		e.srv.interpret = describeThrottle{} // not under test here
		if _, err := (ticketCloser{e.srv}).CloseTicket(ctx, pid, tid, ticketRuns(t, e, wid)[0].ID, note); err != nil {
			t.Fatal(err)
		}
		rec := alice.post("/portal/tickets/"+itoa(tid)+"/confirm", url.Values{"fixed": {"no"}, "confirm_comment": {comment}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("not fixed: %d", rec.Code)
		}
		return flashOf(rec)
	}
	// checkInput checks that texts are in the newest run's input, inside the
	// untrusted ticket block.
	checkInput := func(texts ...string) {
		t.Helper()
		run, err := e.store.GetRun(ctx, ticketRuns(t, e, wid)[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		start, end := strings.Index(run.Input, "<ticket>"), strings.Index(run.Input, "</ticket>")
		for _, want := range texts {
			if i := strings.Index(run.Input, want); i < start || i > end {
				t.Errorf("run input misses %q inside the ticket block:\n%s", want, run.Input)
			}
		}
		if run.TicketID != tid {
			t.Errorf("run ticket = %d", run.TicketID)
		}
	}

	// Follow-up 1, no interpreter: the workflow starts at once.
	flash := notFixed("Fixed the pay button.", "Still fails on mobile.")
	if !strings.Contains(flash, "starts again") || strings.Contains(flash, "run") {
		t.Fatalf("flash: %q", flash)
	}
	if n := len(ticketRuns(t, e, wid)); n != 2 {
		t.Fatalf("runs after follow-up 1: %d", n)
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("interpreter called while off: %d", n)
	}
	checkInput("Title: Checkout broken", "Fixed the pay button.", "still needs work:\nStill fails on mobile.")
	if tk, _ := e.store.GetTicket(ctx, tid); tk.Status != "open" || tk.Followups != 1 {
		t.Fatalf("ticket: %q followups %d", tk.Status, tk.Followups)
	}

	// Follow-up 2 with the interpreter on: questions about the notes first.
	if err := e.store.SetProjectTicketInterpreter(ctx, pid, true); err != nil {
		t.Fatal(err)
	}
	notFixed("Fixed the mobile layout.", "Now the total is wrong.")
	if n := len(ticketRuns(t, e, wid)); n != 2 {
		t.Fatalf("run started before the answers: %d", n)
	}
	calls := e.fake.Calls()
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "Now the total is wrong.") || strings.Contains(calls[0].System, "total is wrong") {
		t.Fatalf("interpreter calls: %d", len(calls))
	}
	if tk, _ := e.store.GetTicket(ctx, tid); !tk.NeedsInfo {
		t.Fatal("ticket does not wait for the answers")
	}
	if rec := a.post("/tickets/"+itoa(tid)+"/rerun", nil); !strings.HasPrefix(flashOf(rec), "error|") || len(ticketRuns(t, e, wid)) != 2 {
		t.Fatal("rerun allowed while the questions wait")
	}
	if rec := alice.post("/portal/tickets/"+itoa(tid)+"/answers", url.Values{"q1": {"/cart"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("answers: %d", rec.Code)
	}
	if n := len(ticketRuns(t, e, wid)); n != 3 {
		t.Fatalf("runs after the answers: %d", n)
	}
	checkInput("Fixed the mobile layout.", "Now the total is wrong.", "A: /cart")

	// Follow-up 3 asks nothing, and the earlier answers stay visible.
	// It is the last automatic one; another "no" only reopens.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: `{"intent":"x","questions":[]}`, StopReason: "end_turn", ServedModel: req.Model.ID}, nil
	}
	notFixed("Fixed the total.", "Third time.")
	for _, body := range []string{a.get("/tickets/" + itoa(tid)).Body.String(), alice.get("/portal/tickets/" + itoa(tid)).Body.String()} {
		if !strings.Contains(body, "Earlier questions and answers") || !strings.Contains(body, "/cart") {
			t.Fatal("the earlier answers are gone from the ticket page")
		}
	}
	if n := len(ticketRuns(t, e, wid)); n != 4 {
		t.Fatalf("runs after follow-up 3: %d", n)
	}
	if flash := notFixed("Fixed again.", "Fourth time."); strings.Contains(flash, "starts again") {
		t.Fatalf("flash past the cap: %q", flash)
	}
	if n := len(ticketRuns(t, e, wid)); n != 4 {
		t.Fatalf("a run started past the cap: %d", n)
	}
	events, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 50})
	logged := false
	for _, ev := range events {
		logged = logged || ev.Kind == "ticket.followup_limit"
	}
	if !logged {
		t.Fatal("the cap is not logged")
	}

	// An administrator can start it again, but not while a run works on it.
	if rec := a.post("/tickets/"+itoa(tid)+"/rerun", nil); !strings.Contains(flashOf(rec), "already working") {
		t.Fatalf("rerun while runs are queued: %q", flashOf(rec))
	}
	for _, r := range ticketRuns(t, e, wid) {
		a.post("/runs/"+itoa(r.ID)+"/cancel", nil)
	}
	if body := a.get("/tickets/" + itoa(tid)).Body.String(); !strings.Contains(body, "/tickets/"+itoa(tid)+"/rerun") {
		t.Fatal("admin page misses Run the workflow again")
	}
	if rec := alice.post("/tickets/"+itoa(tid)+"/rerun", nil); rec.Code == http.StatusSeeOther && strings.HasPrefix(flashOf(rec), "ok|") {
		t.Fatal("a portal user started a rerun")
	}
	if n := len(ticketRuns(t, e, wid)); n != 4 {
		t.Fatalf("portal rerun started a run: %d", n)
	}
	if rec := a.post("/tickets/"+itoa(tid)+"/rerun", nil); !strings.HasPrefix(flashOf(rec), "ok|") {
		t.Fatalf("rerun: %q", flashOf(rec))
	}
	if n := len(ticketRuns(t, e, wid)); n != 5 {
		t.Fatalf("runs after the rerun: %d", n)
	}
	checkInput("Fixed again.", "Fourth time.", "A: /cart")
	if tk, _ := e.store.GetTicket(ctx, tid); tk.Followups != ticketFollowupMax {
		t.Fatalf("followups = %d", tk.Followups)
	}
}

// TestTicketFollowUpScope checks that the scope check reads a follow-up's
// notes: one that conflicts waits for an administrator, whose decline a
// later follow-up cannot get around, and an earlier approval still counts.
func TestTicketFollowUpScope(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, wid, alice := scopeFixture(t, e, "", `{"note":"Cards are in scope.","edits":[]}`)
	verdict := `{"in_scope":true,"reason":""}`
	var checks []string
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		text := `{"note":"Cards are in scope.","edits":[]}`
		if strings.Contains(req.System, "does what it asks for go against") {
			checks = append(checks, req.Prompt)
			text = verdict
		}
		return llm.Result{Text: text, StopReason: "end_turn", ServedModel: req.Model.ID}, nil
	}
	tid := submitScoped(t, e, alice, pid, "Button broken")
	notFixed := func(comment string) string {
		t.Helper()
		e.srv.scope = describeThrottle{}
		if _, err := (ticketCloser{e.srv}).CloseTicket(ctx, pid, tid, ticketRuns(t, e, wid)[0].ID, "Done."); err != nil {
			t.Fatal(err)
		}
		return flashOf(alice.post("/portal/tickets/"+itoa(tid)+"/confirm", url.Values{"fixed": {"no"}, "confirm_comment": {comment}}))
	}

	verdict = outOfScope
	if flash := notFixed("Now also accept cards."); !strings.Contains(flash, "team decides") {
		t.Fatalf("flash: %q", flash)
	}
	if len(checks) != 2 || !strings.Contains(checks[1], "Now also accept cards.") {
		t.Fatalf("the notes were not checked: %q", checks)
	}
	if n := len(ticketRuns(t, e, wid)); n != 1 {
		t.Fatalf("an out-of-scope follow-up started: %d", n)
	}
	if rec := a.post("/tickets/"+itoa(tid)+"/rerun", nil); !strings.HasPrefix(flashOf(rec), "error|") {
		t.Fatal("rerun allowed while the scope decision waits")
	}
	a.post("/tickets/"+itoa(tid)+"/scope/approve", nil)
	if n := len(ticketRuns(t, e, wid)); n != 2 {
		t.Fatalf("runs after the approval: %d", n)
	}
	waitDraft(t, e, tid)

	// In scope again: starts at once, and the run still knows the approval.
	verdict = `{"in_scope":true,"reason":""}`
	notFixed("The button is too small.")
	runs := ticketRuns(t, e, wid)
	if len(runs) != 3 {
		t.Fatalf("runs after an in-scope follow-up: %d", len(runs))
	}
	if run, _ := e.store.GetRun(ctx, runs[0].ID); !strings.Contains(run.Input, "approved it as a change to the project's scope") {
		t.Fatal("the run lost the earlier approval")
	}
	if !strings.HasPrefix(checks[2], "An administrator already approved") {
		t.Fatalf("the check does not know the approval: %s", checks[2])
	}

	// Another ticket's follow-up is declined, then the ticket is resolved by
	// hand: a new follow-up gets no new check that could undo the decision.
	tid = submitScoped(t, e, alice, pid, "Total wrong")
	verdict = outOfScope
	notFixed("And crypto.")
	a.post("/tickets/"+itoa(tid)+"/scope/decline", url.Values{"decline_note": {"No."}})
	if tk, _ := e.store.GetTicket(ctx, tid); tk.Status != "closed" || tk.Scope != store.ScopeDeclined {
		t.Fatalf("declined follow-up: %q %q", tk.Status, tk.Scope)
	}
	if _, err := e.store.AddTicketComment(ctx, store.TicketComment{TicketID: tid, Author: "Administrator", Body: "Resolved."}); err != nil {
		t.Fatal(err)
	}
	a.post("/tickets/"+itoa(tid), url.Values{"status": {"resolved"}, "priority": {"high"}, "type": {"bug"}})
	verdict = `{"in_scope":true,"reason":""}`
	alice.post("/portal/tickets/"+itoa(tid)+"/confirm", url.Values{"fixed": {"no"}, "confirm_comment": {"Please."}})
	if tk, _ := e.store.GetTicket(ctx, tid); tk.Followups != 2 || tk.Status != "open" || tk.Scope != store.ScopeDeclined {
		t.Fatalf("after the second follow-up: %+v", tk)
	}
	if n := len(ticketRuns(t, e, wid)); n != 4 {
		t.Fatalf("a declined ticket started work: %d", n)
	}
}
