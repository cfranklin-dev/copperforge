package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// TestBranchRevert checks issue #100: the Branches tab lists recent commits
// of the default branch with a confirmed Revert button, and a revert adds a
// commit undoing the change on the local default branch, logged, never
// pushed.
func TestBranchRevert(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	m := e.srv.repos.Manager()
	p := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	tab := "/projects/" + itoa(pid) + "/branches"
	base, err := m.Resolve(ctx, p, "agentflow/chat-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CommitChanges(ctx, p, "agentflow/chat-1", base.Commit, []gitrepo.Change{{Path: "a.txt", Content: []byte("a")}}, "add a.txt"); err != nil {
		t.Fatal(err)
	}
	res, err := m.MergeBranch(ctx, p, "agentflow/chat-1", "")
	if err != nil {
		t.Fatal(err)
	}

	body := a.get(tab).Body.String()
	if !strings.Contains(body, "Recent commits on main") || !strings.Contains(body, `name="commit" value="`+res.Commit+`"`) ||
		!strings.Contains(body, "add a.txt") || !strings.Contains(body, "first commit") {
		t.Fatalf("recent commits section: %s", body)
	}

	if rec := a.post(tab+"/revert", url.Values{"commit": {res.Commit}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed revert: %d", rec.Code)
	}
	if rec := a.post(tab+"/revert", url.Values{"commit": {"main"}, "confirm": {"yes"}}); !strings.HasPrefix(flashOf(rec), "error|") {
		t.Fatalf("bad commit flash = %q", flashOf(rec))
	}
	if b, _ := m.ReadFile(pid, "main", "a.txt"); string(b) != "a" {
		t.Fatal("refused revert changed main")
	}

	rec := a.post(tab+"/revert", url.Values{"commit": {res.Commit}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "ok|Reverted "+res.Commit[:10]+" on main") {
		t.Fatalf("revert: %d %q", rec.Code, flashOf(rec))
	}
	if b, _ := m.ReadFile(pid, "main", "a.txt"); b != nil {
		t.Fatalf("a.txt still on main: %q", b)
	}
	if rec := a.post(tab+"/revert", url.Values{"commit": {res.Commit}, "confirm": {"yes"}}); !strings.HasPrefix(flashOf(rec), "warn|Nothing was reverted") {
		t.Fatalf("second revert flash = %q", flashOf(rec))
	}
	evs, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid})
	found := false
	for _, ev := range evs {
		found = found || ev.Kind == "git.reverted"
	}
	if !found {
		t.Fatalf("no git.reverted event: %+v", evs)
	}
}
