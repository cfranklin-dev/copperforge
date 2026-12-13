package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestTechPrefs (issue #184): global preferences, a project's own fields on
// top, and a project post without the fields keeping them.
func TestTechPrefs(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()

	if rec := a.post("/settings/tech", url.Values{"tp_language": {"Go"}, "tp_css": {"Plain CSS\r\nDark mode"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	if body := a.get("/settings").Body.String(); !strings.Contains(body, `value="Go"`) || !strings.Contains(body, "Plain CSS\nDark mode") {
		t.Fatal("Settings does not show the saved preferences")
	}
	long := strings.Repeat("x", 201)
	if rec := a.post("/settings/tech", url.Values{"tp_language": {long}}); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), long) {
		t.Fatalf("too long: %d", rec.Code)
	}

	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	page := "/projects/" + itoa(pid)
	if body := a.get(page + "/edit").Body.String(); !strings.Contains(body, `placeholder="Go"`) {
		t.Fatal("the project form does not show the global value")
	}
	form := url.Values{"name": {"Shop"}, "default_branch": {"main"}, "tp_language": {"Rust"}, "tp_css": {""}}
	if rec := a.post(page, form); rec.Code != http.StatusSeeOther {
		t.Fatalf("project: %d %s", rec.Code, rec.Body)
	}
	want := "- Language: Rust\n- CSS and design:\n  Plain CSS\n  Dark mode"
	if got := e.store.TechPrefsNote(ctx, pid); got != want {
		t.Fatalf("effective: %q", got)
	}
	form.Del("tp_language")
	form.Del("tp_css")
	a.post(page, form)
	if got := e.store.TechPrefsNote(ctx, pid); got != want {
		t.Fatalf("a post without the fields changed them: %q", got)
	}
	if got := e.store.TechPrefsNote(ctx, 0); !strings.Contains(got, "Language: Go") {
		t.Fatalf("global: %q", got)
	}
	if req := e.srv.planRequest(ctx, "x"); !strings.Contains(req.System, "<tech_preferences>\n- Language: Go") {
		t.Fatal("the wizard's planner does not get the preferences")
	}
	// Clearing a project's field goes back to the global one.
	form.Set("tp_language", "")
	a.post(page, form)
	if got := e.store.TechPrefsNote(ctx, pid); !strings.Contains(got, "Language: Go") {
		t.Fatalf("cleared: %q", got)
	}
}
