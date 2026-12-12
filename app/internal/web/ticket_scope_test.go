package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// scopeFixture is interpretFixture with the scope check on and a context
// that states a constraint.
func scopeFixture(t *testing.T, e *testEnv, check, draft string) (pid, wid int64, alice *authed) {
	t.Helper()
	pid, wid, alice, _ = interpretFixture(t, e)
	p, _ := e.store.GetProject(t.Context(), pid)
	p.Context = "# Shop\n\nCash only: no card payments.\n\nSECRET-DETAIL"
	if err := e.store.UpdateProject(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetProjectScopeCheck(t.Context(), pid, true); err != nil {
		t.Fatal(err)
	}
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		text := interpretJSON
		switch {
		case strings.Contains(req.System, "Draft the matching change"):
			text = draft
		case strings.Contains(req.System, "does what it asks for go against"):
			text = check
		}
		return llm.Result{Text: text, StopReason: "end_turn", ServedModel: req.Model.ID, InputTokens: 10}, nil
	}
	return pid, wid, alice
}

func submitScoped(t *testing.T, e *testEnv, u *authed, pid int64, title string) int64 {
	t.Helper()
	e.srv.scope = describeThrottle{}
	return submitTicket(t, e, u, pid, "bug", title)
}

func waitDraft(t *testing.T, e *testEnv, tid int64) store.ScopeChange {
	t.Helper()
	for range 200 {
		if c, err := e.store.TicketScopeChange(t.Context(), tid); err == nil && c.Status != store.ChangeDrafting {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no draft")
	return store.ScopeChange{}
}

const outOfScope = `{"in_scope":false,"reason":"Asks for <b>card</b> payments; the shop is cash only."}`

// TestTicketScopeApprove follows an out-of-scope ticket: held, approved,
// worked on, its context change drafted, edited and accepted.
func TestTicketScopeApprove(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, wid, alice := scopeFixture(t, e, outOfScope,
		`{"note":"Card payments are in scope.","edits":[{"old":"Cash only: no card payments.","new":"Cash and cards."},{"old":"not in the context","new":"x"}]}`)
	tid := submitScoped(t, e, alice, pid, "Accept cards")
	if n := len(ticketRuns(t, e, wid)); n != 0 {
		t.Fatalf("run started without a decision: %d", n)
	}
	req := e.fake.Calls()[0]
	if len(req.Tools) != 0 || req.OutputSchema == nil || strings.Contains(req.System, "Accept cards") || !strings.Contains(req.Prompt, "<ticket>\nTitle: Accept cards") {
		t.Fatal("the check's request is not narrow")
	}

	// The submitter learns only that the team decides.
	page := alice.get("/portal/tickets/" + itoa(tid)).Body.String()
	if !strings.Contains(page, "Waiting for a decision") || strings.Contains(page, "cash only") || strings.Contains(page, "/scope/") {
		t.Fatal("portal page misses the notice or shows the reason")
	}
	if rec := alice.post("/tickets/"+itoa(tid)+"/scope/approve", nil); rec.Code == http.StatusSeeOther && len(ticketRuns(t, e, wid)) != 0 {
		t.Fatal("the submitter approved the scope change")
	}
	page = a.get("/tickets/" + itoa(tid)).Body.String()
	if !strings.Contains(page, "Asks for &lt;b&gt;card&lt;/b&gt; payments") || !strings.Contains(page, "/scope/approve") {
		t.Fatal("admin page misses the escaped reason or the button")
	}
	// No other way in starts the work.
	if run, _ := e.srv.startTicketRunNow(ctx, tid, ""); run != 0 {
		t.Fatal("started a ticket that waits for a decision")
	}

	for range 2 { // a double submit starts one run and one draft
		if rec := a.post("/tickets/"+itoa(tid)+"/scope/approve", nil); rec.Code != http.StatusSeeOther {
			t.Fatalf("approve: %d", rec.Code)
		}
	}
	runs := ticketRuns(t, e, wid)
	if len(runs) != 1 {
		t.Fatalf("runs after approval: %d", len(runs))
	}
	run, _ := e.store.GetRun(ctx, runs[0].ID)
	if i := strings.Index(run.Input, "approved it as a change to the project's scope"); i < 0 || i > strings.Index(run.Input, "<ticket>") {
		t.Fatalf("run input misses the approval: %s", run.Input)
	}

	c := waitDraft(t, e, tid)
	if c.Note != "Card payments are in scope." || len(c.Edits) != 1 {
		t.Fatalf("draft: %+v", c)
	}
	link := scopeChangeURL(pid, c.ID)
	if body := a.get("/projects/" + itoa(pid)).Body.String(); !strings.Contains(body, link) {
		t.Fatal("project page misses the scope change")
	}
	page = a.get(link).Body.String()
	if !strings.Contains(page, "Cash and cards.") {
		t.Fatal("review page misses the edited context")
	}
	p, _ := e.store.GetProject(ctx, pid)
	if !strings.Contains(p.Context, "Cash only") {
		t.Fatal("the context changed before it was accepted")
	}
	form := url.Values{"note": {"Cards are allowed."}, "context": {"# Shop\r\n\r\nCash and cards, edited."}, "base": {"stale"}}
	if rec := a.post(link+"/accept", form); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stale accept: %d", rec.Code)
	}
	form.Set("base", contextHash(p.Context))
	if rec := a.post(link+"/accept", form); rec.Code != http.StatusSeeOther {
		t.Fatalf("accept: %d", rec.Code)
	}
	p, _ = e.store.GetProject(ctx, pid)
	if !strings.HasPrefix(p.Context, "# Shop\n\nCash and cards, edited.\n\n"+store.ScopeHeading) || !strings.HasSuffix(p.Context, "- Cards are allowed.") {
		t.Fatalf("context: %q", p.Context)
	}
	if rec := a.post(link+"/remove", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	if p, _ = e.store.GetProject(ctx, pid); strings.Contains(p.Context, "Cards are allowed") {
		t.Fatal("removed decision still in the context")
	}
}

// TestTicketScopeDecline checks that declining closes the ticket with the
// note and starts nothing, also after a reopen.
func TestTicketScopeDecline(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, wid, alice := scopeFixture(t, e, outOfScope, "")
	tid := submitScoped(t, e, alice, pid, "Accept cards")
	if rec := a.post("/tickets/"+itoa(tid)+"/scope/decline", url.Values{"decline_note": {" "}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("decline without a note: %d", rec.Code)
	}
	if rec := a.post("/tickets/"+itoa(tid)+"/scope/decline", url.Values{"decline_note": {"We only take cash."}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("decline: %d", rec.Code)
	}
	if tk, _ := e.store.GetTicket(t.Context(), tid); tk.Status != "closed" {
		t.Fatalf("status: %s", tk.Status)
	}
	if page := alice.get("/portal/tickets/" + itoa(tid)).Body.String(); !strings.Contains(page, "We only take cash.") {
		t.Fatal("the submitter does not see the note")
	}
	a.post("/tickets/"+itoa(tid), url.Values{"status": {"open"}, "priority": {"high"}, "type": {"bug"}})
	if run, _ := e.srv.startTicketRunNow(t.Context(), tid, ""); run != 0 || len(ticketRuns(t, e, wid)) != 0 {
		t.Fatal("a declined ticket started work")
	}
}

// TestTicketScopeVerdicts checks which tickets wait: those that fit start at
// once, and every failed check fails closed.
func TestTicketScopeVerdicts(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, wid, alice := scopeFixture(t, e, `{"in_scope":true,"reason":""}`, "")
	fits := submitScoped(t, e, alice, pid, "Fits")
	if n := len(ticketRuns(t, e, wid)); n != 1 {
		t.Fatalf("a ticket that fits did not start: %d", n)
	}
	if strings.Contains(a.get("/tickets/"+itoa(fits)).Body.String(), `id="ticket-scope"`) {
		t.Fatal("scope card on a ticket that fits")
	}
	for name, respond := range map[string]func(context.Context, llm.Request) (llm.Result, error){
		"error": func(context.Context, llm.Request) (llm.Result, error) { return llm.Result{}, errors.New("down") },
		"refusal": func(context.Context, llm.Request) (llm.Result, error) {
			return llm.Result{Text: `{"in_scope":true,"reason":""}`, StopReason: "refusal"}, nil
		},
		"no verdict": func(context.Context, llm.Request) (llm.Result, error) {
			return llm.Result{Text: `{"reason":""}`, StopReason: "end_turn"}, nil
		},
	} {
		e.fake.Respond = respond
		tid := submitScoped(t, e, alice, pid, name)
		if c, err := e.store.GetTicketScope(ctx, tid); err != nil || c.State != store.ScopePending || !c.Failed {
			t.Fatalf("%s: %+v %v", name, c, err)
		}
	}
	// Approving a ticket whose check failed starts it without a draft.
	e.srv.scope = describeThrottle{}
	ts, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid, Limit: 1})
	a.post("/tickets/"+itoa(ts[0].ID)+"/scope/approve", nil)
	if n := len(ticketRuns(t, e, wid)); n != 2 {
		t.Fatalf("runs: %d", n)
	}
	if _, err := e.store.TicketScopeChange(ctx, ts[0].ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("draft for a failed check: %v", err)
	}

	// The check and the questions are separate switches of one form.
	calls := len(e.fake.Calls())
	if rec := a.post("/projects/"+itoa(pid)+"/ticket-triggers", url.Values{"workflow_bug": {itoa(wid)}, "interpreter": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", rec.Code)
	}
	if p, _ := e.store.GetProject(ctx, pid); p.ScopeCheck || !p.TicketInterpreter {
		t.Fatal("switches not saved")
	}
	submitScoped(t, e, alice, pid, "Interpreter only")
	if n := len(e.fake.Calls()) - calls; n != 1 {
		t.Fatalf("calls with only the interpreter on: %d", n)
	}
}
