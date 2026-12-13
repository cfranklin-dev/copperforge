package web

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestProjectMadeIn checks the footer opt-out on the project form (issue
// #189): a post without the box keeps the footer on, ticking it turns the
// footer off, unticking turns it on again, and both changes are logged.
func TestProjectMadeIn(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	if body := a.get("/projects/new/basic").Body.String(); !strings.Contains(body, `name="made_in_off"`) || strings.Contains(body, `name="made_in_off" checked`) {
		t.Fatal("the new project form lacks the opt-out or starts with it ticked")
	}
	rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}})
	loc := rec.Header().Get("Location")
	projects, _ := e.store.ListProjects(ctx)
	pid := projects[0].ID
	if p, _ := e.store.GetProject(ctx, pid); p.NoMadeIn {
		t.Fatal("a new project has the footer off")
	}
	if rec := a.post(loc, url.Values{"name": {"Shop"}, "default_branch": {"main"}, "made_in_off": {"on"}}); rec.Code != 303 {
		t.Fatalf("save: %d", rec.Code)
	}
	if p, _ := e.store.GetProject(ctx, pid); !p.NoMadeIn {
		t.Fatal("ticking did not turn the footer off")
	}
	if !strings.Contains(a.get(loc+"/edit").Body.String(), `name="made_in_off" checked`) {
		t.Fatal("the opt-out does not show as ticked")
	}
	if rec := a.post(loc, url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != 303 {
		t.Fatalf("save: %d", rec.Code)
	}
	if p, _ := e.store.GetProject(ctx, pid); p.NoMadeIn {
		t.Fatal("unticking did not turn the footer on")
	}
	events, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 50})
	n := 0
	for _, ev := range events {
		if ev.Kind == "project.made_in" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("made_in events = %d", n)
	}
}
