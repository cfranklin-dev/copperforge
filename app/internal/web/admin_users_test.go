package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
)

const adminUserPassword = "admin-user-password-1"

// adminLogin signs in as a user who is an administrator, following next,
// and returns a client for that session.
func (e *testEnv) adminLogin(username, password, next string) *authed {
	e.t.Helper()
	rec := e.do(postForm("/login", url.Values{"username": {username}, "password": {password}, "next": {next}}))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != next {
		e.t.Fatalf("admin login: %d %q, want %q", rec.Code, rec.Header().Get("Location"), next)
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

// TestAdminUsers checks users who are administrators (issue #86): they reach
// the admin pages and make changes, their rights are checked on every
// request, and portal users cannot grant themselves the flag.
func TestAdminUsers(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()

	// An administrator needs a 12-character password.
	if rec := a.post("/users", url.Values{"username": {"dana"}, "password": {"short-pw-10"}, "admin": {"on"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "at least 12 characters") {
		t.Fatalf("short admin password: %d", rec.Code)
	}
	if rec := a.post("/users", url.Values{"username": {"dana"}, "display_name": {"Dana"}, "password": {adminUserPassword}, "admin": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create admin user: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post("/users", url.Values{"username": {"erin"}, "password": {userPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create portal user: %d", rec.Code)
	}
	users, _ := e.store.ListUsers(ctx)
	var dana, erin store.User
	for _, u := range users {
		switch u.Username {
		case "dana":
			dana = u
		case "erin":
			erin = u
		}
	}
	if !dana.Admin || erin.Admin {
		t.Fatalf("flags: dana %v, erin %v", dana.Admin, erin.Admin)
	}
	list := a.get("/users").Body.String()
	if !strings.Contains(list, "Administrator") || !strings.Contains(list, "Portal user") {
		t.Fatalf("users page lacks roles: %s", list)
	}
	if page := a.get("/users/" + itoa(dana.ID) + "/edit").Body.String(); !strings.Contains(page, `name="admin" checked`) {
		t.Fatal("edit form does not show the administrator flag")
	}

	// Dana logs in, keeps the next target, and has full access.
	d := e.adminLogin("dana", adminUserPassword, "/agents")
	for _, path := range []string{"/", "/projects", "/agents", "/settings", "/users", "/tickets", "/chat"} {
		if rec := d.get(path); rec.Code != http.StatusOK {
			t.Errorf("GET %s as an administrator user: %d", path, rec.Code)
		}
	}
	if rec := d.get("/portal"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/tickets" {
		t.Errorf("portal for an administrator user: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := d.post("/projects", url.Values{"name": {"Dana's"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project as an administrator user: %d %s", rec.Code, rec.Body)
	}
	noCSRF := postForm("/projects", url.Values{"name": {"No CSRF"}, "default_branch": {"main"}, "csrf_token": {"wrong"}})
	noCSRF.AddCookie(d.cookie)
	if rec := e.do(noCSRF); rec.Code != http.StatusForbidden {
		t.Fatalf("POST without a valid CSRF token: %d", rec.Code)
	}
	evs, _ := e.store.ListEvents(ctx, store.EventFilter{Limit: 50})
	logged := false
	for _, ev := range evs {
		logged = logged || (ev.Kind == "auth.login" && strings.Contains(ev.Message, `Administrator "dana"`))
	}
	if !logged {
		t.Error("login event does not name the administrator user")
	}

	// Dana may manage users, but not demote or delete herself.
	if rec := d.post("/users/"+itoa(dana.ID), url.Values{"username": {"dana"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "your own administrator rights") {
		t.Fatalf("self-demotion: %d", rec.Code)
	}
	if rec := d.post("/users/"+itoa(dana.ID)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("self-delete: %d", rec.Code)
	}
	if _, err := e.store.GetUser(ctx, dana.ID); err != nil {
		t.Fatal("administrator user deleted her own account")
	}

	// A portal user cannot make itself an administrator.
	u := e.userLogin("erin", userPassword)
	if rec := u.post("/users/"+itoa(erin.ID), url.Values{"username": {"erin"}, "admin": {"on"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("portal user self-promotion: %d", rec.Code)
	}
	if got, _ := e.store.GetUser(ctx, erin.ID); got.Admin {
		t.Fatal("portal user became an administrator")
	}

	// Promoting an existing user needs a new administrator-length password.
	if rec := a.post("/users/"+itoa(erin.ID), url.Values{"username": {"erin"}, "admin": {"on"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "Set a new password") {
		t.Fatalf("promotion without a password: %d", rec.Code)
	}
	if got, _ := e.store.GetUser(ctx, erin.ID); got.Admin {
		t.Fatal("promoted without a new password")
	}
	if rec := a.post("/users/"+itoa(erin.ID), url.Values{"username": {"erin"}, "admin": {"on"}, "password": {adminUserPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("promotion with a password: %d %s", rec.Code, rec.Body)
	}
	if got, _ := e.store.GetUser(ctx, erin.ID); !got.Admin {
		t.Fatal("promotion not saved")
	}
	// Saving an administrator without touching the password is fine.
	if rec := a.post("/users/"+itoa(erin.ID), url.Values{"username": {"erin"}, "display_name": {"Erin"}, "admin": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("edit administrator: %d %s", rec.Code, rec.Body)
	}

	// Demotion by another administrator signs Dana out; as a portal user
	// she is then denied the admin pages.
	if rec := a.post("/users/"+itoa(dana.ID), url.Values{"username": {"dana"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("demote: %d %s", rec.Code, rec.Body)
	}
	if rec := d.get("/agents"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("session after demotion: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	p := e.userLogin("dana", adminUserPassword)
	if rec := p.get("/agents"); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/portal" {
		t.Fatalf("demoted user on an admin page: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// The flag is read per request: a promotion made directly in the store
	// (no session reset) applies on the next request.
	full, _ := e.store.GetUser(ctx, dana.ID)
	full.Admin = true
	if err := e.store.UpdateUser(ctx, full, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateSession(ctx, store.Session{IDHash: hashToken("dana-token"), CSRFToken: "c", UserID: dana.ID, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	req := mustGet("/agents")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "dana-token"})
	if rec := e.do(req); rec.Code != http.StatusOK {
		t.Fatalf("promoted session: %d", rec.Code)
	}
	if _, err := e.store.DB().W.ExecContext(ctx, `UPDATE users SET is_admin = 0 WHERE id = ?`, dana.ID); err != nil {
		t.Fatal(err)
	}
	req = mustGet("/agents")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "dana-token"})
	if rec := e.do(req); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/portal" {
		t.Fatalf("demoted in the database, same session: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
