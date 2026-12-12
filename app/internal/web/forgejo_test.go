package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/config"
	"copperforge/internal/store"
)

const forgejoToken = "forgejo-test-token-123"

// fakeForgejo is a minimal Forgejo API for acme/shop.
type fakeForgejo struct {
	srv *httptest.Server

	mu         sync.Mutex
	hooks      []map[string]any
	issues     []map[string]any
	comments   []string
	states     []string
	failIssues bool
	badAuth    int
}

func newFakeForgejo(t *testing.T) *fakeForgejo {
	f := &fakeForgejo{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeForgejo) repoJSON() map[string]any {
	return map[string]any{
		"name": "shop", "full_name": "acme/shop", "description": "The shop", "default_branch": "trunk", "empty": true,
		"clone_url": f.srv.URL + "/acme/shop.git", "html_url": f.srv.URL + "/acme/shop", "owner": map[string]string{"login": "acme"},
	}
}

func (f *fakeForgejo) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "token "+forgejoToken {
		f.badAuth++
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	out := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch p := r.Method + " " + r.URL.Path; {
	case p == "GET /api/v1/user":
		out(map[string]string{"login": "bot"})
	case p == "GET /api/v1/repos/search":
		out(map[string]any{"ok": true, "data": []any{f.repoJSON()}})
	case p == "GET /api/v1/repos/acme/shop":
		out(f.repoJSON())
	case p == "GET /api/v1/repos/acme/shop/hooks":
		out(f.hooks)
	case p == "POST /api/v1/repos/acme/shop/hooks":
		in["id"] = len(f.hooks) + 1
		f.hooks = append(f.hooks, in)
		out(in)
	case strings.HasPrefix(p, "PATCH /api/v1/repos/acme/shop/hooks/"):
		f.hooks[0]["config"], f.hooks[0]["events"] = in["config"], in["events"]
		f.hooks[0]["patched"] = true
		out(f.hooks[0])
	case p == "POST /api/v1/repos/acme/shop/issues":
		if f.failIssues {
			w.WriteHeader(http.StatusForbidden)
			out(map[string]string{"message": "token does not have scope write:issue"})
			return
		}
		f.issues = append(f.issues, in)
		out(map[string]any{"number": 7, "html_url": f.srv.URL + "/acme/shop/issues/7", "state": "open"})
	case p == "PATCH /api/v1/repos/acme/shop/issues/7":
		f.states = append(f.states, fmt.Sprint(in["state"]))
		out(map[string]any{"number": 7})
	case p == "POST /api/v1/repos/acme/shop/issues/7/comments":
		f.comments = append(f.comments, fmt.Sprint(in["body"]))
		out(map[string]any{"id": 1})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setupForgejo(t *testing.T, e *testEnv, a *authed, f *fakeForgejo, mirror bool) {
	t.Helper()
	v := url.Values{"forgejo_url": {f.srv.URL}, "forgejo_token": {forgejoToken}}
	if mirror {
		v.Set("forgejo_mirror", "on")
	}
	if rec := a.post("/settings/forgejo", v); rec.Code != http.StatusSeeOther {
		t.Fatalf("save forgejo settings: %d %s", rec.Code, rec.Body)
	}
}

func TestForgejoSettingsAndFallbackToken(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	f := newFakeForgejo(t)

	if rec := a.post("/settings/forgejo", url.Values{"forgejo_url": {"not a url"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad url: %d", rec.Code)
	}
	if rec := a.post("/settings/forgejo", url.Values{"forgejo_token": {forgejoToken}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("token without url: %d", rec.Code)
	}
	setupForgejo(t, e, a, f, false)
	page := a.get("/settings").Body.String()
	if strings.Contains(page, forgejoToken) || !strings.Contains(page, f.srv.URL) || !strings.Contains(page, "configured") {
		t.Fatal("settings page leaks the token or misses the instance")
	}
	// Changing the instance without a new token would send the old token elsewhere.
	if rec := a.post("/settings/forgejo", url.Values{"forgejo_url": {"https://other.example.com"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("url change without token: %d", rec.Code)
	}
	if rec := a.post("/settings/forgejo/test", nil); !strings.Contains(rec.Body.String(), "as bot") {
		t.Fatalf("test connection: %s", rec.Body)
	}

	// Projects on the instance without their own token use the global token;
	// projects elsewhere, or with their own token, do not.
	on, _ := e.store.CreateProject(ctx, store.Project{Name: "On", RepoURL: f.srv.URL + "/acme/shop.git", DefaultBranch: "main"})
	off, _ := e.store.CreateProject(ctx, store.Project{Name: "Off", RepoURL: "https://elsewhere.example.com/acme/shop.git", DefaultBranch: "main"})
	own, _ := e.store.CreateProject(ctx, store.Project{Name: "Own", RepoURL: f.srv.URL + "/acme/own.git", DefaultBranch: "main"})
	_ = e.store.SetProjectToken(ctx, own, "project-token")
	for id, want := range map[int64]string{on: forgejoToken, off: "", own: "project-token"} {
		_, proj, err := e.srv.repos.LoadProject(ctx, id)
		if err != nil || proj.Remote.Token != want {
			t.Errorf("project %d token = %q (%v), want %q", id, proj.Remote.Token, err, want)
		}
	}
	if body := a.get("/projects/" + itoa(on) + "/git").Body.String(); !strings.Contains(body, "using the global Forgejo token") {
		t.Error("git tab does not mention the global token")
	}
	if body := a.get("/projects/" + itoa(off) + "/git").Body.String(); strings.Contains(body, "using the global Forgejo token") {
		t.Error("git tab claims the global token for another host")
	}

	if rec := a.post("/settings/forgejo", url.Values{"forgejo_clear": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatal("clear")
	}
	if _, proj, _ := e.srv.repos.LoadProject(ctx, on); proj.Remote.Token != "" {
		t.Fatal("token still used after removing the integration")
	}
	if f.badAuth != 0 {
		t.Fatalf("%d requests without the token", f.badAuth)
	}
}

func TestForgejoImportAndWebhook(t *testing.T) {
	e := newTestEnv(t, withPassword, func(c *config.Config) { c.BaseURL = "https://agentflow.example.com" })
	a := e.authed()
	f := newFakeForgejo(t)

	if rec := a.get("/forgejo/repos"); rec.Code != http.StatusSeeOther {
		t.Fatalf("repos without integration: %d", rec.Code)
	}
	setupForgejo(t, e, a, f, false)
	if body := a.get("/projects").Body.String(); !strings.Contains(body, `href="/forgejo/repos"`) {
		t.Fatal("projects page lacks the Forgejo import link")
	}
	body := a.get("/forgejo/repos").Body.String()
	if !strings.Contains(body, "acme/shop") || !strings.Contains(body, "Create project") {
		t.Fatalf("repo list: %s", body)
	}
	if rec := a.post("/forgejo/import", url.Values{"repo": {"bad"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad repo: %d", rec.Code)
	}
	rec := a.post("/forgejo/import", url.Values{"repo": {"acme/shop"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	projects, _ := e.store.ListProjects(t.Context())
	if len(projects) != 1 || projects[0].RepoURL != f.srv.URL+"/acme/shop.git" || projects[0].DefaultBranch != "trunk" || projects[0].Description != "The shop" {
		t.Fatalf("imported project: %+v", projects)
	}
	p := projects[0]
	if body := a.get("/forgejo/repos").Body.String(); !strings.Contains(body, "Open project") {
		t.Fatal("imported repository not marked")
	}
	// Importing the same repository again opens the existing project.
	if rec := a.post("/forgejo/import", url.Values{"repo": {"acme/shop"}}); !strings.Contains(flashOf(rec), "already belongs") {
		t.Fatalf("second import: %q", flashOf(rec))
	}
	if again, _ := e.store.ListProjects(t.Context()); len(again) != 1 {
		t.Fatalf("duplicate project created: %d", len(again))
	}

	// Register the workflow webhook, then update it after a token rotation.
	if rec := a.post("/workflows", url.Values{"project_id": {itoa(p.ID)}, "name": {"Triage"}, "blueprint": {"code-commit"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("workflow: %d %s", rec.Code, rec.Body)
	}
	wfs, _ := e.store.ListWorkflows(t.Context(), p.ID)
	wf := wfs[0]
	page := a.get("/workflows/" + itoa(wf.ID)).Body.String()
	if !strings.Contains(page, "Register on <code>acme/shop</code>") {
		t.Fatal("workflow page lacks the Forgejo registration form")
	}
	if rec := a.post("/workflows/"+itoa(wf.ID)+"/webhook/forgejo", url.Values{"event": {"bogus"}}); !strings.Contains(flashOf(rec), "at least one event") {
		t.Fatalf("no events: %q", flashOf(rec))
	}
	rec = a.post("/workflows/"+itoa(wf.ID)+"/webhook/forgejo", url.Values{"event": {"push", "issues"}})
	if !strings.Contains(flashOf(rec), "Registered the webhook on acme/shop") {
		t.Fatalf("register: %q", flashOf(rec))
	}
	wf, _ = e.store.GetWorkflow(t.Context(), wf.ID)
	if !wf.WebhookEnabled || len(f.hooks) != 1 {
		t.Fatalf("enabled %v hooks %d", wf.WebhookEnabled, len(f.hooks))
	}
	cfg := f.hooks[0]["config"].(map[string]any)
	if cfg["url"] != "https://agentflow.example.com/hooks/workflows/"+itoa(wf.ID) || cfg["secret"] != wf.WebhookToken || f.hooks[0]["type"] != "gitea" {
		t.Fatalf("hook: %+v", f.hooks[0])
	}
	_ = a.post("/workflows/"+itoa(wf.ID)+"/webhook/rotate", nil)
	wf, _ = e.store.GetWorkflow(t.Context(), wf.ID)
	rec = a.post("/workflows/"+itoa(wf.ID)+"/webhook/forgejo", url.Values{"event": {"push"}})
	if !strings.Contains(flashOf(rec), "Updated the webhook") || len(f.hooks) != 1 || f.hooks[0]["patched"] != true ||
		f.hooks[0]["config"].(map[string]any)["secret"] != wf.WebhookToken {
		t.Fatalf("update: %q %+v", flashOf(rec), f.hooks)
	}
}

func TestForgejoTicketMirroring(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	f := newFakeForgejo(t)
	setupForgejo(t, e, a, f, true)
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", RepoURL: f.srv.URL + "/acme/shop.git", DefaultBranch: "main"})
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Local", DefaultBranch: "main"})
	if rec := a.post("/users", url.Values{"username": {"dana"}, "display_name": {"Dana"}, "password": {userPassword},
		"project": {itoa(pid), itoa(other)}}); rec.Code != http.StatusSeeOther {
		t.Fatal("create user")
	}
	u := e.userLogin("dana", userPassword)

	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Cart empties"}, "body": {"Steps: add, reload"},
		"type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("ticket: %d", rec.Code)
	}
	tickets, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid})
	tk := tickets[0]
	if tk.ForgeIssue != 7 || tk.ForgeRepo != "acme/shop" || len(f.issues) != 1 || f.issues[0]["title"] != "Cart empties" ||
		!strings.Contains(f.issues[0]["body"].(string), "Steps: add, reload") || !strings.Contains(f.issues[0]["body"].(string), "submitted by Dana") {
		t.Fatalf("mirror: %+v %+v", tk, f.issues)
	}
	if body := u.get("/portal/tickets/" + itoa(tk.ID)).Body.String(); strings.Contains(body, "acme/shop#7") {
		t.Fatal("portal shows the Forgejo issue link")
	}
	if body := a.get("/tickets/" + itoa(tk.ID)).Body.String(); !strings.Contains(body, "acme/shop#7") {
		t.Fatal("admin ticket page lacks the issue link")
	}

	_ = u.post("/portal/tickets/"+itoa(tk.ID)+"/comments", url.Values{"body": {"Still broken"}})
	_ = a.post("/tickets/"+itoa(tk.ID)+"/comments", url.Values{"body": {"Looking"}})
	if len(f.comments) != 2 || !strings.Contains(f.comments[0], "**Dana**") || !strings.Contains(f.comments[1], "Looking") {
		t.Fatalf("comments: %q", f.comments)
	}
	_ = a.post("/tickets/"+itoa(tk.ID), url.Values{"status": {"resolved"}, "priority": {"high"}, "type": {"bug"}})
	_ = a.post("/tickets/"+itoa(tk.ID), url.Values{"status": {"resolved"}, "priority": {"low"}, "type": {"bug"}}) // no status change
	_ = a.post("/tickets/"+itoa(tk.ID), url.Values{"status": {"open"}, "priority": {"low"}, "type": {"bug"}})
	if strings.Join(f.states, ",") != "closed,open" {
		t.Fatalf("states: %v", f.states)
	}

	// A close-ticket step's note and close reach the issue too (issue #36).
	if _, err := (ticketCloser{e.srv}).CloseTicket(ctx, pid, tk.ID, 1, "Fixed in abc123."); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.states, ",") != "closed,open,closed" || len(f.comments) != 3 ||
		!strings.Contains(f.comments[2], "**Copperforge**") || !strings.Contains(f.comments[2], "Fixed in abc123.") {
		t.Fatalf("close-ticket mirror: states %v, comments %q", f.states, f.comments)
	}

	// A project not on the instance is not mirrored; nor is a failed call fatal.
	_ = u.post("/portal/tickets", url.Values{"project_id": {itoa(other)}, "title": {"Local"}, "type": {"task"}, "priority": {"low"}})
	if len(f.issues) != 1 {
		t.Fatal("ticket of a project elsewhere was mirrored")
	}
	f.failIssues = true
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Second"}, "type": {"bug"}, "priority": {"low"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("ticket with failing mirror: %d", rec.Code)
	}
	tickets, _ = e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid})
	second := tickets[0]
	if second.ForgeIssue != 0 || !strings.Contains(second.ForgeError, "write:issue") {
		t.Fatalf("failed mirror: %+v", second)
	}
	page := a.get("/tickets/" + itoa(second.ID)).Body.String()
	if !strings.Contains(page, "Last sync failed") || !strings.Contains(page, "Create issue on Forgejo") {
		t.Fatal("admin page lacks the failure or the retry button")
	}
	f.failIssues = false
	if rec := a.post("/tickets/"+itoa(second.ID)+"/mirror", nil); !strings.HasPrefix(flashOf(rec), "ok|") {
		t.Fatalf("manual mirror: %q", flashOf(rec))
	}
	if tk, _ := e.store.GetTicket(ctx, second.ID); tk.ForgeIssue != 7 || tk.ForgeError != "" {
		t.Fatalf("after manual mirror: %+v", tk)
	}
	if rec := u.post("/tickets/"+itoa(second.ID)+"/mirror", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("portal user mirror: %d", rec.Code)
	}
}
