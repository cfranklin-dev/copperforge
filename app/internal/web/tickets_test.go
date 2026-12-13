package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

const userPassword = "user-password-123"

// userLogin signs in as a portal user and returns a client for that session.
func (e *testEnv) userLogin(username, password string) *authed {
	e.t.Helper()
	rec := e.do(postForm("/login", url.Values{"username": {username}, "password": {password}}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/portal" {
		e.t.Fatalf("user login: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body)
	}
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == sessionCookie {
			sess, err := e.store.GetSession(e.t.Context(), hashToken(ck.Value))
			if err != nil {
				e.t.Fatal(err)
			}
			return &authed{e: e, cookie: ck, csrf: sess.CSRFToken}
		}
	}
	e.t.Fatal("no session cookie")
	return nil
}

func TestUserAdminAndPortalTickets(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p1, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	p2, _ := e.store.CreateProject(ctx, store.Project{Name: "Secret", DefaultBranch: "main"})

	// Validation: reserved name, short password, unknown project.
	rec := a.post("/users", url.Values{"username": {"Admin"}, "password": {"short"}, "project": {"999"}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid user: %d", rec.Code)
	}
	for _, want := range []string{"reserved", "at least 10", "Choose projects"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("user form missing error %q", want)
		}
	}
	if strings.Contains(rec.Body.String(), `value="short"`) {
		t.Error("password rendered back into the form")
	}
	if rec := a.post("/users", url.Values{"username": {"alice"}, "display_name": {"Alice A"}, "password": {userPassword},
		"project": {itoa(p1)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create user: %d %s", rec.Code, rec.Body)
	}
	if body := a.get("/users").Body.String(); !strings.Contains(body, "alice") || !strings.Contains(body, "Shop") || strings.Contains(body, "Secret<") {
		t.Fatalf("users page: %s", body)
	}
	if rec := a.post("/users", url.Values{"username": {"ALICE"}, "password": {userPassword}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate user: %d", rec.Code)
	}

	// Wrong password and unknown user both fail the same way.
	for _, f := range []url.Values{{"username": {"alice"}, "password": {"wrong-password"}}, {"username": {"nobody"}, "password": {userPassword}}} {
		if rec := e.do(postForm("/login", f)); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad login %v: %d", f, rec.Code)
		}
	}
	u := e.userLogin("alice", userPassword)

	// The portal shows only the member project.
	home := u.get("/portal")
	if home.Code != http.StatusOK || !strings.Contains(home.Body.String(), "Shop") || strings.Contains(home.Body.String(), "Secret") {
		t.Fatalf("portal: %d %s", home.Code, home.Body)
	}
	if strings.Contains(home.Body.String(), `href="/agents"`) || !strings.Contains(home.Body.String(), "Alice A") {
		t.Fatal("portal shows the admin nav or misses the user name")
	}
	form := u.get("/portal/tickets/new").Body.String()
	if !strings.Contains(form, `name="csrf_token"`) {
		t.Fatal("portal form without a CSRF field")
	}
	// The type starts at none and must be chosen (issue #75).
	if !strings.Contains(form, `<select id="type" name="type" required><option value="" disabled selected>None (choose a type)</option>`) ||
		strings.Contains(form, `value="bug" selected`) {
		t.Fatal("ticket type does not default to none")
	}
	for _, typ := range []string{"", "none"} {
		rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(p1)}, "title": {"x"}, "type": {typ}, "priority": {"high"}})
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Choose a type.") {
			t.Fatalf("ticket without a type %q: %d", typ, rec.Code)
		}
	}

	// A ticket for a project the user is not a member of is rejected.
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(p2)}, "title": {"x"}, "type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("foreign project ticket: %d", rec.Code)
	}
	rec = u.post("/portal/tickets", url.Values{"project_id": {itoa(p1)}, "title": {"Checkout broken"}, "body": {"<script>x</script>"},
		"type": {"bug"}, "priority": {"high"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create ticket: %d %s", rec.Code, rec.Body)
	}
	tickets, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: p1})
	if len(tickets) != 1 || tickets[0].UserID == 0 || tickets[0].Status != "open" {
		t.Fatalf("tickets: %+v", tickets)
	}
	tid := itoa(tickets[0].ID)
	view := u.get("/portal/tickets/" + tid).Body.String()
	if !strings.Contains(view, "Checkout broken") || strings.Contains(view, "<script>x</script>") {
		t.Fatal("ticket view missing or unescaped")
	}
	if rec := u.post("/portal/tickets/"+tid+"/comments", url.Values{"body": {"Any news?"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("user comment: %d", rec.Code)
	}

	// The administrator sees, filters, triages and answers it.
	if body := a.get("/tickets?priority=high&type=bug&status=active&age=day").Body.String(); !strings.Contains(body, "Checkout broken") {
		t.Fatal("admin ticket list misses the ticket")
	}
	if body := a.get("/tickets?priority=low").Body.String(); strings.Contains(body, "Checkout broken") {
		t.Fatal("priority filter not applied")
	}
	if body := a.get("/tickets?status=bogus&age=bogus&project_id=x").Body.String(); !strings.Contains(body, "Checkout broken") {
		t.Fatal("unknown filter values should be ignored")
	}
	if body := a.get("/projects/" + itoa(p1) + "/tickets").Body.String(); !strings.Contains(body, "Checkout broken") || !strings.Contains(body, "Alice A") {
		t.Fatal("project tickets page misses the ticket")
	}
	if body := a.get("/projects/" + itoa(p2) + "/tickets").Body.String(); strings.Contains(body, "Checkout broken") {
		t.Fatal("ticket listed under another project")
	}
	if rec := a.post("/tickets/"+tid, url.Values{"status": {"in_progress"}, "priority": {"urgent"}, "type": {"bug"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("triage: %d", rec.Code)
	}
	if rec := a.post("/tickets/"+tid, url.Values{"status": {"nope"}, "priority": {"urgent"}, "type": {"bug"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad triage: %d", rec.Code)
	}
	if rec := a.post("/tickets/"+tid+"/comments", url.Values{"body": {"On it"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("admin comment: %d", rec.Code)
	}
	if rec := a.get("/tickets/" + tid); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Any news?") ||
		!strings.Contains(rec.Body.String(), `name="csrf_token"`) {
		t.Fatalf("admin ticket view: %d", rec.Code)
	}
	view = u.get("/portal/tickets/" + tid).Body.String()
	for _, want := range []string{"On it", "Administrator", "Any news?", "in progress", "urgent"} {
		if !strings.Contains(view, want) {
			t.Errorf("user's ticket view missing %q", want)
		}
	}

	// Another user cannot see it.
	if rec := a.post("/users", url.Values{"username": {"bob"}, "password": {userPassword}, "project": {itoa(p1)}}); rec.Code != http.StatusSeeOther {
		t.Fatal("create bob")
	}
	b := e.userLogin("bob", userPassword)
	if rec := b.get("/portal/tickets/" + tid); rec.Code != http.StatusNotFound {
		t.Fatalf("other user's ticket: %d", rec.Code)
	}
	if rec := b.post("/portal/tickets/"+tid+"/comments", url.Values{"body": {"hi"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("comment on other user's ticket: %d", rec.Code)
	}

	// Removing alice from the project hides the ticket at once.
	users, _ := e.store.ListUsers(ctx)
	var aliceID int64
	for _, x := range users {
		if x.Username == "alice" {
			aliceID = x.ID
		}
	}
	if rec := a.post("/users/"+itoa(aliceID), url.Values{"username": {"alice"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("update alice: %d %s", rec.Code, rec.Body)
	}
	if rec := u.get("/portal/tickets/" + tid); rec.Code != http.StatusNotFound {
		t.Fatalf("ticket visible after removal from project: %d", rec.Code)
	}
	if strings.Contains(u.get("/portal").Body.String(), "Checkout broken") {
		t.Fatal("portal lists a ticket of a project the user left")
	}

	// A password change ends alice's session; deleting bob ends his.
	if rec := a.post("/users/"+itoa(aliceID), url.Values{"username": {"alice"}, "password": {"another-password-1"}}); rec.Code != http.StatusSeeOther {
		t.Fatal("reset password")
	}
	if rec := u.get("/portal"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("session after password change: %d", rec.Code)
	}
	bobID := users[1].ID
	if users[1].Username != "bob" {
		bobID = users[0].ID
	}
	if rec := a.post("/users/"+itoa(bobID)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatal("delete bob")
	}
	if rec := b.get("/portal"); rec.Code != http.StatusSeeOther {
		t.Fatalf("session after delete: %d", rec.Code)
	}

	// The administrator's portal holds only their own tickets (issue #195).
	if rec := a.get("/portal?status="); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Checkout broken") {
		t.Fatalf("admin portal: %d %s", rec.Code, rec.Body)
	}
	if rec := a.get("/portal/tickets/" + tid); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted user's ticket on the admin's portal: %d", rec.Code)
	}
	if rec := a.post("/tickets/"+tid+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatal("delete ticket")
	}
}

// TestPortalUserDeniedAdminRoutes checks the default-deny rule: a portal
// user's session reaches only the portal, logout and public paths.
func TestPortalUserDeniedAdminRoutes(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	if rec := a.post("/users", url.Values{"username": {"carol"}, "password": {userPassword}, "project": {itoa(p.ID)}}); rec.Code != http.StatusSeeOther {
		t.Fatal("create user")
	}
	tid, _ := e.store.CreateTicket(t.Context(), store.Ticket{ProjectID: p.ID, Title: "t", Type: "bug", Priority: "low"})
	u := e.userLogin("carol", userPassword)

	gets := []string{
		"/", "/projects", "/projects/" + itoa(p.ID), "/projects/" + itoa(p.ID) + "/tickets", "/projects/" + itoa(p.ID) + "/download", "/projects/new",
		"/agents", "/workflows", "/workflows/" + itoa(wf.ID), "/runs", "/runs/1", "/activity", "/settings",
		"/chat", "/tickets", "/tickets/" + itoa(tid), "/users", "/users/new",
	}
	for _, path := range gets {
		rec := u.get(path)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/portal" {
			t.Errorf("GET %s: %d %q, want redirect to /portal", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	// htmx and SSE requests get a 403 instead of a redirect.
	for _, path := range []string{"/runs/1/events", "/runs/1/panel", "/projects/" + itoa(p.ID) + "/analysis"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("HX-Request", "true")
		req.AddCookie(u.cookie)
		if rec := e.do(req); rec.Code != http.StatusForbidden {
			t.Errorf("htmx GET %s: %d", path, rec.Code)
		}
	}
	posts := []string{
		"/projects", "/projects/" + itoa(p.ID), "/projects/" + itoa(p.ID) + "/delete", "/projects/" + itoa(p.ID) + "/repo/check",
		"/agents", "/workflows/" + itoa(wf.ID) + "/runs", "/workflows/" + itoa(wf.ID) + "/delete", "/runs/1/approve", "/runs/1/push",
		"/settings", "/settings/test", "/chat", "/chat/new", "/tickets/" + itoa(tid), "/tickets/" + itoa(tid) + "/comments",
		"/tickets/" + itoa(tid) + "/delete", "/users", "/users/1/delete",
	}
	for _, path := range posts {
		if rec := u.post(path, url.Values{"name": {"x"}, "confirm": {"yes"}}); rec.Code != http.StatusForbidden {
			t.Errorf("POST %s: %d, want 403", path, rec.Code)
		}
	}
	if _, err := e.store.GetTicket(t.Context(), tid); err != nil {
		t.Fatal("ticket deleted by a portal user")
	}
	if rec := u.post("/logout", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("logout: %d", rec.Code)
	}
}

// TestLoginThrottlePerAccount checks that a portal user's successful login
// does not clear failed administrator attempts from the same address.
func TestLoginThrottlePerAccount(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if rec := a.post("/users", url.Values{"username": {"erin"}, "password": {userPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatal("create user")
	}
	adminFail := func() int {
		return e.do(postForm("/login", url.Values{"password": {"wrong-admin-password"}})).Code
	}
	for i := 0; i < 4; i++ {
		if code := adminFail(); code != http.StatusUnauthorized {
			t.Fatalf("admin attempt %d: %d", i, code)
		}
		e.userLogin("erin", userPassword) // must not reset the admin counter
	}
	if code := adminFail(); code != http.StatusUnauthorized {
		t.Fatalf("fifth admin attempt: %d", code)
	}
	if code := adminFail(); code != http.StatusTooManyRequests {
		t.Fatalf("admin login not throttled after five failures: %d", code)
	}
	// "admin" and a blank user name are the same account.
	if rec := e.do(postForm("/login", url.Values{"username": {"Admin"}, "password": {testPassword}})); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("throttle bypassed with user name admin: %d", rec.Code)
	}
	// The user's own account is unaffected.
	e.userLogin("erin", userPassword)
}
