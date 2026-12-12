package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// prodConflictProject gives a local project whose prod branch changed
// policies.html differently from main, so Promote stops (issue #166).
func prodConflictProject(t *testing.T, e *testEnv, a *authed) int64 {
	t.Helper()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "policies.html", "<p>one</p>\n<p>two</p>\n<p>three</p>\n")
	tab := "/projects/" + itoa(pid) + "/deploy"
	if f := flashOf(a.post(tab+"/promote", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "Promoted main to prod") {
		t.Fatalf("first promote: %q", f)
	}
	m := e.srv.repos.Manager()
	gp := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	repo, err := git.PlainOpen(m.Path(pid))
	if err != nil {
		t.Fatal(err)
	}
	prodRef, _ := repo.Reference("refs/heads/prod", true)
	hot, err := m.CommitChanges(ctx, gp, "agentflow/run-2", prodRef.Hash().String(), []gitrepo.Change{
		{Path: "policies.html", Content: []byte("<p>one</p>\n<p>PROD</p>\n<p>three</p>\n")}, {Path: "hotfix.txt", Content: []byte("fix\n")}}, "fix: hotfix on prod")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/prod", plumbing.NewHash(hot.Commit))); err != nil {
		t.Fatal(err)
	}
	commitToMain(t, e, pid, "agentflow/run-3", "policies.html", "<p>one</p>\n<p>DEV</p>\n<p>three</p>\n")
	f := flashOf(a.post(tab+"/promote", url.Values{"confirm": {"yes"}}))
	if !strings.Contains(f, "merge conflict in policies.html") || !strings.Contains(f, "Dev and prod card") {
		t.Fatalf("conflicting promote: %q", f)
	}
	return pid
}

// TestProdConflictByHand covers issue #166's hand resolution: the Dev and
// prod card names the conflict and links to the page, the page shows both
// sides with a choice per file, unconfirmed, incomplete and marker-holding
// forms change nothing, and a valid choice merges prod into main so the
// next Promote goes through.
func TestProdConflictByHand(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid := prodConflictProject(t, e, a)
	page := "/projects/" + itoa(pid) + "/deploy/conflict"
	body := a.get("/projects/" + itoa(pid) + "/branches").Body.String()
	for _, want := range []string{`id="prod-conflict"`, `href="` + page + `"`, `action="` + page + `/resolve"`, "<code>policies.html</code>"} {
		if !strings.Contains(body, want) {
			t.Errorf("Branches tab lacks %q", want)
		}
	}
	body = a.get("/projects/" + itoa(pid) + "/deploy").Body.String()
	for _, want := range []string{`id="prod-conflict"`, `href="` + page + `"`, `action="` + page + `/resolve"`} {
		if !strings.Contains(body, want) {
			t.Errorf("Deploy tab lacks %q", want)
		}
	}
	body = a.get(page).Body.String()
	for _, want := range []string{"PROD", "DEV", `name="pick-0" value="dev"`, `name="pick-0" value="prod"`, `name="pick-0" value="edit"`,
		`name="text-0"`, "&lt;&lt;&lt;&lt;&lt;&lt;&lt; main", `name="path-0" value="policies.html"`, "fix: hotfix on prod", `name="csrf_token"`} {
		if !strings.Contains(body, want) {
			t.Errorf("conflict page lacks %q", want)
		}
	}
	if strings.Contains(body, "hotfix.txt") {
		t.Error("conflict page lists a file without conflict")
	}
	dev := between(body, `name="dev" value="`, `"`)
	prod := between(body, `name="prod" value="`, `"`)
	form := func(pick, text string) url.Values {
		return url.Values{"confirm": {"yes"}, "dev": {dev}, "prod": {prod}, "files": {"1"}, "path-0": {"policies.html"}, "pick-0": {pick}, "text-0": {text}}
	}
	mainBefore := readMain(t, e, pid, "policies.html")
	if rec := a.post(page, url.Values{"dev": {dev}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	if rec := a.post(page, form("", "")); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "choose how to resolve policies.html") {
		t.Fatalf("no pick: %d", rec.Code)
	}
	marked := "<<<<<<< main\nx\n=======\ny\n>>>>>>> prod\n"
	if rec := a.post(page, form("edit", marked)); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Remove the conflict markers") ||
		!strings.Contains(rec.Body.String(), `value="edit" checked`) {
		t.Fatalf("markers: %d", rec.Code)
	}
	if f := flashOf(a.post(page, url.Values{"confirm": {"yes"}, "dev": {prod}, "prod": {dev}, "files": {"1"}, "path-0": {"policies.html"}, "pick-0": {"dev"}})); !strings.Contains(f, "changed since") {
		t.Fatalf("stale tips: %q", f)
	}
	if readMain(t, e, pid, "policies.html") != mainBefore {
		t.Fatal("a refused resolution changed main")
	}

	rec := a.post(page, form("edit", "<p>one</p>\r\n<p>BOTH</p>\r\n<p>three</p>\r\n"))
	if rec.Header().Get("Location") != "/projects/"+itoa(pid)+"/branches" || !strings.Contains(flashOf(rec), "Merged prod into main") {
		t.Fatalf("resolve: %d %q", rec.Code, flashOf(rec))
	}
	if got := readMain(t, e, pid, "policies.html"); got != "<p>one</p>\n<p>BOTH</p>\n<p>three</p>\n" {
		t.Fatalf("main policies.html = %q", got)
	}
	if got := readMain(t, e, pid, "hotfix.txt"); got != "fix\n" {
		t.Fatalf("main hotfix.txt = %q", got)
	}
	for _, tab := range []string{"branches", "deploy"} {
		if body := a.get("/projects/" + itoa(pid) + "/" + tab).Body.String(); strings.Contains(body, `id="prod-conflict"`) {
			t.Errorf("%s tab still shows the conflict", tab)
		}
	}
	if body := a.get(page).Body.String(); !strings.Contains(body, "without conflicts now") {
		t.Error("page after resolving")
	}
	if f := flashOf(a.post("/projects/"+itoa(pid)+"/deploy/promote", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "Promoted main to prod") {
		t.Fatalf("promote after resolving: %q", f)
	}
	evs, _ := e.store.ListEvents(context.Background(), store.EventFilter{ProjectID: pid})
	found := false
	for _, ev := range evs {
		found = found || ev.Kind == "git.prod_resolved"
	}
	if !found {
		t.Error("no git.prod_resolved event")
	}
}

// TestProdConflictWithClaude covers the other button: a confirmed request
// starts the internal resolver workflow from the prepared merge of prod
// into main.
func TestProdConflictWithClaude(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid := prodConflictProject(t, e, a)
	path := "/projects/" + itoa(pid) + "/deploy/conflict/resolve"
	if rec := a.post(path, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	rec := a.post(path, url.Values{"confirm": {"yes"}})
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/runs/") {
		t.Fatalf("resolve: %q %q", loc, flashOf(rec))
	}
	rid, _ := pathInt(strings.TrimPrefix(loc, "/runs/"))
	run, err := e.store.GetRun(context.Background(), rid)
	if err != nil || run.Trigger != store.TriggerResolve || run.RepoBase == "" ||
		!strings.Contains(run.Input, "branch prod and the default branch main") || !strings.Contains(run.Input, "policies.html") || !strings.Contains(run.Input, "fix: hotfix on prod") {
		t.Fatalf("resolver run: %+v %v", run, err)
	}
	if got := readMain(t, e, pid, "policies.html"); !strings.Contains(got, "DEV") {
		t.Fatal("starting the resolver changed main")
	}
}

func between(s, start, end string) string {
	i := strings.Index(s, start)
	if i < 0 {
		return ""
	}
	s = s[i+len(start):]
	if j := strings.Index(s, end); j >= 0 {
		return s[:j]
	}
	return ""
}
