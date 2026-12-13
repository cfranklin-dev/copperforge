package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestAdminsSubmitTickets checks the portal for administrators (issue
// #195): the built-in one and administrator users submit tickets for any
// project without a membership, see only their own there, and answer a
// resolved ticket like any submitter.
func TestAdminsSubmitTickets(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	if body := a.get("/portal").Body.String(); !strings.Contains(body, "There are no projects yet") {
		t.Fatal("portal without projects")
	}
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	for _, u := range []url.Values{
		{"username": {"dana"}, "display_name": {"Dana D"}, "password": {adminUserPassword}, "admin": {"on"}},
		{"username": {"alice"}, "password": {userPassword}}, // member of nothing
	} {
		if rec := a.post("/users", u); rec.Code != http.StatusSeeOther {
			t.Fatalf("create user: %d %s", rec.Code, rec.Body)
		}
	}
	d := e.adminLogin("dana", adminUserPassword, "/agents")
	alice := e.userLogin("alice", userPassword)

	form := a.get("/portal/tickets/new?project_id=" + itoa(pid)).Body.String()
	if !strings.Contains(form, `<option value="`+itoa(pid)+`" selected>Shop`) || !strings.Contains(form, `href="/settings"`) {
		t.Fatal("the admin's form lacks the project or the admin navigation")
	}
	submit := func(who *authed, title string) string {
		t.Helper()
		rec := who.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {title}, "type": {"bug"}, "priority": {"low"}})
		loc := rec.Header().Get("Location")
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/portal/tickets/") {
			t.Fatalf("submit %s: %d %q", title, rec.Code, loc)
		}
		return strings.TrimPrefix(loc, "/portal/tickets/")
	}
	builtin, danas := submit(a, "From the admin"), submit(d, "From Dana")
	if rec := alice.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"x"}, "type": {"bug"}, "priority": {"low"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a portal user without membership submitted: %d", rec.Code)
	}
	if rec := a.post("/portal/tickets", url.Values{"project_id": {"999"}, "title": {"x"}, "type": {"bug"}, "priority": {"low"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ticket for a missing project: %d", rec.Code)
	}

	// A ticket whose submitter is gone has no user either, and belongs to nobody.
	orphan, err := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, Title: "Orphan", Type: "bug", Priority: "low"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name       string
		who        *authed
		own, other string
		title, not string
	}{
		{"built-in", a, builtin, danas, "From the admin", "From Dana"},
		{"user", d, danas, builtin, "From Dana", "From the admin"},
	} {
		list := c.who.get("/portal").Body.String()
		if !strings.Contains(list, c.title) || strings.Contains(list, c.not) || strings.Contains(list, "Orphan") {
			t.Errorf("%s: the portal does not list exactly their own tickets", c.name)
		}
		if rec := c.who.get("/portal/tickets/" + c.own); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `href="/tickets/`+c.own+`"`) {
			t.Errorf("%s: own ticket %d", c.name, rec.Code)
		}
		for _, id := range []string{c.other, itoa(orphan)} {
			if rec := c.who.get("/portal/tickets/" + id); rec.Code != http.StatusNotFound {
				t.Errorf("%s: someone else's ticket %s on the portal: %d", c.name, id, rec.Code)
			}
		}
		if !strings.Contains(c.who.get("/tickets/"+c.own).Body.String(), "Open as submitter") ||
			strings.Contains(c.who.get("/tickets/"+c.other).Body.String(), "Open as submitter") {
			t.Errorf("%s: the submitter link is wrong", c.name)
		}
	}
	list := a.get("/tickets").Body.String()
	if !strings.Contains(list, "<td>Administrator</td>") || !strings.Contains(list, "<td>Dana D</td>") {
		t.Error("the ticket list does not name the submitters")
	}

	// Resolving waits for the administrator's answer too; an ownerless
	// ticket closes at once.
	tid, _ := strconv.ParseInt(builtin, 10, 64)
	if _, status, err := e.store.ResolveTicket(ctx, store.TicketComment{TicketID: tid, Author: closeTicketAuthor, Body: "Done."}); err != nil || status != "resolved" {
		t.Fatalf("resolve: %q %v", status, err)
	}
	if _, status, err := e.store.ResolveTicket(ctx, store.TicketComment{TicketID: orphan, Author: closeTicketAuthor, Body: "Done."}); err != nil || status != "closed" {
		t.Fatalf("resolve ownerless: %q %v", status, err)
	}
	if !strings.Contains(a.get("/portal/tickets/"+builtin).Body.String(), "Is this fixed?") {
		t.Fatal("the administrator is not asked to confirm")
	}
	if rec := a.post("/portal/tickets/"+builtin+"/confirm", url.Values{"fixed": {"no"}, "confirm_comment": {"Still broken"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("confirm: %d", rec.Code)
	}
	cs, _ := e.store.ListTicketComments(ctx, tid)
	if tk, _ := e.store.GetTicket(ctx, tid); tk.Status != "open" || len(cs) != 2 || cs[1].Author != store.BuiltinAdminName {
		t.Fatalf("after the answer: %q %+v", tk.Status, cs)
	}
}
