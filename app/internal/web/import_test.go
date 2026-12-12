package web

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
)

// serveGitOverHTTPS makes https:// git URLs resolve to local repositories
// (the URL path is the directory) for the duration of the test.
func serveGitOverHTTPS(t *testing.T) {
	old := client.Protocols["https"]
	client.InstallProtocol("https", server.NewClient(server.DefaultLoader))
	t.Cleanup(func() { client.InstallProtocol("https", old) })
}

// docsRepo creates a repository with a README and AGENTS.md on master and
// returns its git directory.
func docsRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"README.md": "# Shop\n\nAn online store for widgets.\n",
		"AGENTS.md": "Always run make test.\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	wt, _ := repo.Worktree()
	if err := wt.AddGlob("*.md"); err != nil {
		t.Fatal(err)
	}
	sig := &object.Signature{Name: "Dev", Email: "dev@example.com", When: time.Now()}
	if _, err := wt.Commit("docs", &git.CommitOptions{Author: sig, Committer: sig}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, ".git")
}

// flashOf returns the flash message a response set ("kind|message").
func flashOf(rec *httptestRecorder) string {
	for _, c := range rec.Result().Cookies() {
		if c.Name == flashCookie {
			v, _ := url.QueryUnescape(c.Value)
			return v
		}
	}
	return ""
}

func TestRepoNameFromURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://git.example.com/org/shop.git":  "shop",
		"https://git.example.com/org/shop/":     "shop",
		"git@git.example.com:org/api.git":       "api",
		"ssh://git@git.example.com:222/x/y.git": "y",
		"git@host:solo.git":                     "solo",
	} {
		if got := repoNameFromURL(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestImportRepository(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()

	if !strings.Contains(a.get("/projects").Body.String(), "/projects/import") {
		t.Error("projects page has no import link")
	}
	if rec := a.get("/projects/import"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Import repository") {
		t.Fatalf("form: %d", rec.Code)
	}
	if rec := a.post("/projects/import", url.Values{}); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Enter the URL") {
		t.Fatalf("missing URL: %d", rec.Code)
	}

	// Success: branch detected (master, not the "main" placeholder), docs read.
	src := docsRepo(t)
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + src}, "name": {"Shop"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	loc := strings.TrimSuffix(rec.Header().Get("Location"), "/import")
	if loc == rec.Header().Get("Location") {
		t.Fatalf("import redirects to %q, not the import wizard", loc)
	}
	ps, _ := e.store.ListProjects(ctx)
	if len(ps) != 1 {
		t.Fatalf("projects = %d", len(ps))
	}
	p := ps[0]
	if p.DefaultBranch != "master" || p.Description != "An online store for widgets." ||
		!strings.Contains(p.Context, "Always run make test.") || !strings.Contains(p.Context, "## README.md") {
		t.Fatalf("project = %+v", p)
	}
	if f := flashOf(rec); !strings.HasPrefix(f, "ok|Imported Shop: run branches start from master") || !strings.Contains(f, "README.md") {
		t.Fatalf("flash = %q", f)
	}
	if page := a.get(loc).Body.String(); !strings.Contains(page, "Always run make test.") {
		t.Fatal("project Info tab lacks the context")
	}
	if page := a.get(loc + "/git").Body.String(); !strings.Contains(page, "Import from repository") {
		t.Fatal("project page lacks the import button or context")
	}

	// Duplicate name.
	if rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + src}, "name": {"shop"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("duplicate: %d", rec.Code)
	}

	// Re-import keeps edited context.
	p.Context = "Hand-written notes"
	if err := e.store.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	rec = a.post(loc+"/repo/import", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("re-import: %d", rec.Code)
	}
	if p2, _ := e.store.GetProject(ctx, p.ID); p2.Context != "Hand-written notes" || p2.DefaultBranch != "master" {
		t.Fatalf("re-import overwrote: %+v", p2)
	}
	if f := flashOf(rec); !strings.Contains(f, "existing description and context were kept") {
		t.Fatalf("re-import flash = %q", f)
	}

	// Unreachable: the project is still created (named after the URL) with a warning.
	rec = a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid/nowhere/broken.git"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("broken import: %d %s", rec.Code, rec.Body)
	}
	if f := flashOf(rec); !strings.HasPrefix(f, "warn|Project created, but the repository could not be read yet.") {
		t.Fatalf("broken import flash = %q", f)
	}
	page := a.get(rec.Header().Get("Location")).Body.String()
	if !strings.Contains(page, "<h1>Import broken</h1>") || !strings.Contains(page, `id="import-connect"`) {
		t.Fatal("broken import did not create a project named after the URL, waiting in the connect phase")
	}
}
