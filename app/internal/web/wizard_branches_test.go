package web

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// TestSupersededImportBranch checks issue #193: the branch of an earlier
// import attempt is not offered for Merge or Resolve, and both refuse it,
// so it cannot put its old files back over the confirmed import.
func TestSupersededImportBranch(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	wf, _, _, err := e.srv.ensureInternal(ctx, pid, store.GlobalImport, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateImport(ctx, pid); err != nil {
		t.Fatal(err)
	}
	run := func() int64 {
		t.Helper()
		id, err := e.store.CreateImportRun(ctx, wf.ID, "x", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.FinishRun(ctx, id, store.RunSucceeded, "", ""); err != nil {
			t.Fatal(err)
		}
		return id
	}
	old, accepted := run(), run()
	m := e.srv.repos.Manager()
	gp := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, gp, gitrepo.RunBranch(old), "")
	if err != nil {
		t.Fatal(err)
	}
	commit := func(id int64, text string) {
		t.Helper()
		if _, err := m.CommitChanges(ctx, gp, gitrepo.RunBranch(id), start.Commit, []gitrepo.Change{{Path: "app.txt", Content: []byte(text)}}, text); err != nil {
			t.Fatal(err)
		}
	}
	commit(old, "old\n")
	commit(accepted, "accepted\n")
	if _, err := m.MergeBranch(ctx, gp, gitrepo.RunBranch(accepted), ""); err != nil {
		t.Fatal(err)
	}

	tab := "/projects/" + itoa(pid) + "/branches"
	form := url.Values{"branch": {gitrepo.RunBranch(old)}, "confirm": {"yes"}}
	check := func(label, flash string) {
		t.Helper()
		body := a.get(tab).Body.String()
		if !strings.Contains(body, gitrepo.RunBranch(old)) || !strings.Contains(body, label) ||
			strings.Contains(body, tab+"/merge") || strings.Contains(body, tab+"/resolve") {
			t.Errorf("the Branches tab does not say %q, or offers the branch", label)
		}
		if b := a.get("/runs/" + itoa(old) + "/conflict").Body.String(); strings.Contains(b, "/branches/resolve") || !strings.Contains(b, label) {
			t.Errorf("the conflict popup does not say %q: %s", label, b)
		}
		for _, action := range []string{"/merge", "/resolve"} {
			if f := flashOf(a.post(tab+action, form)); !strings.Contains(f, flash) {
				t.Errorf("%s flash = %q", action, f)
			}
		}
		if got := readMain(t, e, pid, "app.txt"); got != "accepted\n" {
			t.Fatalf("app.txt on main = %q", got)
		}
		if runs, _ := e.store.ListRuns(ctx, store.RunFilter{}); len(runs) != 2 {
			t.Fatalf("a resolver run was started: %d runs", len(runs))
		}
	}
	check("merged from the import page", "still being imported") // before it is confirmed
	imp, _ := e.store.GetImport(ctx, pid)
	imp.Phase, imp.Locked, imp.RunID = store.ImportDone, false, accepted
	if err := e.store.SaveImport(ctx, imp); err != nil {
		t.Fatal(err)
	}
	check("superseded import attempt", "superseded import attempt")
}
