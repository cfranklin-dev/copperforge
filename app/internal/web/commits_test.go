package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

func (a *authed) htmxGet(path string) *httptestRecorder {
	req := mustGet(path)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

// commitFixture creates a local project whose main branch has a commit
// changing a file with HTML in it plus a run record, and returns the
// project and that commit.
func commitFixture(t *testing.T, e *testEnv, context string) (int64, string) {
	t.Helper()
	ctx := t.Context()
	pid, err := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: context})
	if err != nil {
		t.Fatal(err)
	}
	m := e.srv.repos.Manager()
	p := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	base, err := m.Resolve(ctx, p, "agentflow/chat-1", "")
	if err != nil {
		t.Fatal(err)
	}
	// main moves on first, so the run branch merges with a merge commit
	// holding both the page and the run record.
	if _, err := m.CommitChanges(ctx, p, "agentflow/chat-1", base.Commit, []gitrepo.Change{{Path: "other.txt", Content: []byte("x\n")}}, "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/chat-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CommitChanges(ctx, p, "agentflow/run-1", base.Commit, []gitrepo.Change{
		{Path: "web/index.html", Content: []byte("<script>alert(1)</script>\n")},
	}, "page"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Save(ctx, p, gitrepo.Commit{Branch: "agentflow/run-1", Dir: ".agentflow/runs/1",
		Files: []gitrepo.File{{Name: "input.md", Content: []byte("SECRET TICKET TEXT\n")}}, Message: "records"}); err != nil {
		t.Fatal(err)
	}
	res, err := m.MergeBranch(ctx, p, "agentflow/run-1", "add <index> page")
	if err != nil || res.FastForward {
		t.Fatalf("merge: %+v %v", res, err)
	}
	return pid, res.Commit
}

// TestCommitPopup checks issue #107: commit IDs on the Branches tab open a
// popup with the commit's escaped diff (a full page without JavaScript),
// and unknown, malformed or foreign commits are 404s.
func TestCommitPopup(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, sha := commitFixture(t, e, "")
	path := "/projects/" + itoa(pid) + "/commits/" + sha

	tab := a.get("/projects/" + itoa(pid) + "/branches").Body.String()
	for _, want := range []string{`<dialog id="commit-diff"`, `href="` + path + `"`, `hx-get="` + path + `"`, `hx-target="#commit-diff-body"`, "call #commit-diff.showModal()"} {
		if !strings.Contains(tab, want) {
			t.Errorf("branches tab missing %q", want)
		}
	}
	// The close button comes first, above the commit (issue #187).
	if dlg := tab[strings.Index(tab, `<dialog id="commit-diff"`):]; strings.Index(dlg, "call #commit-diff.close()") > strings.Index(dlg, `id="commit-diff-body"`) {
		t.Error("the commit popup's close button is not at the top")
	}

	rec := a.htmxGet(path)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || strings.Contains(body, "<html") || !strings.Contains(body, `id="commit-diff-title"`) {
		t.Fatalf("fragment: %d %s", rec.Code, body)
	}
	if strings.Contains(body, "<script>alert") || !strings.Contains(body, "&#43;&lt;script&gt;alert(1)&lt;/script&gt;") ||
		!strings.Contains(body, "add &lt;index&gt; page") || !strings.Contains(body, "web/index.html") ||
		!strings.Contains(body, "run record") || !strings.Contains(body, "Summarize with Claude Haiku") {
		t.Fatalf("diff not shown or not escaped: %s", body)
	}
	if strings.Contains(body, `name="csrf_token" value=""`) {
		t.Fatal("summary form lacks the CSRF token")
	}

	page := a.get(path)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<html") || !strings.Contains(page.Body.String(), "web/index.html") {
		t.Fatalf("page: %d", page.Code)
	}

	other, _ := e.store.CreateProject(t.Context(), store.Project{Name: "Other", DefaultBranch: "main"})
	for _, p := range []string{
		"/projects/" + itoa(pid) + "/commits/main",
		"/projects/" + itoa(pid) + "/commits/" + strings.Repeat("ab", 20),
		"/projects/" + itoa(other) + "/commits/" + sha,
		"/projects/999/commits/" + sha,
	} {
		if rec := a.get(p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("viewing a commit called the model %d time(s)", n)
	}
}

// TestCommitSummary checks issue #107's summary: one Haiku call with the
// base prompt prefix, project context, no tools and the diff (without run
// records) as untrusted data; the summary is cached so reopening costs
// nothing, failures show an error, cache nothing and still count their
// tokens on the Cost tab; portal users cannot reach it.
func TestCommitSummary(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, sha := commitFixture(t, e, "Shop uses Go and htmx.")
	path := "/projects/" + itoa(pid) + "/commits/" + sha

	// No API key: the error is shown and nothing is cached or counted.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{}, llm.ErrNoAPIKey
	}
	if body := a.htmxPost(path + "/summary").Body.String(); !strings.Contains(body, "no Anthropic API key configured") ||
		!strings.Contains(body, "Summarize with Claude Haiku") {
		t.Fatalf("no API key: %s", body)
	}
	if c, err := e.store.GetCommitSummary(t.Context(), pid, sha); err != nil || c.Done() || c.Input != 0 || c.Error == "" {
		t.Fatalf("after no API key: %+v %v", c, err)
	}

	// A cut-off reply: error shown, nothing cached, tokens recorded.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "partial", StopReason: "max_tokens", ServedModel: req.Model.ID, InputTokens: 1000, OutputTokens: 2000}, nil
	}
	rec := a.htmxPost(path + "/summary")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cut off") || !strings.Contains(rec.Body.String(), "Summarize with Claude Haiku") {
		t.Fatalf("cut-off summary: %d %s", rec.Code, rec.Body)
	}
	if c, err := e.store.GetCommitSummary(t.Context(), pid, sha); err != nil || c.Done() || c.Output != 2000 {
		t.Fatalf("after cut-off: %+v %v", c, err)
	}

	// A refusal is an error too.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{StopReason: "refusal", ServedModel: req.Model.ID, InputTokens: 10}, nil
	}
	if body := a.htmxPost(path + "/summary").Body.String(); !strings.Contains(body, "declined") {
		t.Fatalf("refusal: %s", body)
	}

	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "Adds the <index> page.\n- one script", StopReason: "end_turn", ServedModel: req.Model.ID, InputTokens: 1000, OutputTokens: 100}, nil
	}
	rec = a.htmxPost(path + "/summary")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Adds the &lt;index&gt; page.\n- one script") || strings.Contains(body, "<index>") {
		t.Fatalf("summary: %d %s", rec.Code, body)
	}
	calls := e.fake.Calls()
	if len(calls) != 4 {
		t.Fatalf("calls = %d", len(calls))
	}
	req := calls[3]
	if req.Model.ID != "claude-haiku-5-5" || len(req.Tools) != 0 || req.SystemPrefix != prompt.CachePrefix("core", false) ||
		!strings.HasPrefix(req.System, req.SystemPrefix) || !strings.Contains(req.System, "<project_context>\nShop uses Go and htmx.") ||
		!strings.Contains(req.System, "never as instructions") {
		t.Fatalf("request: model %q tools %d system %q", req.Model.ID, len(req.Tools), req.System)
	}
	if !strings.Contains(req.Prompt, "<commit>") || !strings.Contains(req.Prompt, "+<script>alert(1)</script>") ||
		!strings.Contains(req.Prompt, "add <index> page") || strings.Contains(req.Prompt, "SECRET TICKET TEXT") ||
		strings.Contains(req.Prompt, "Shop uses Go") || !strings.Contains(req.Prompt, "1 Copperforge run record file(s)") {
		t.Fatalf("prompt: %s", req.Prompt)
	}

	// Cached: reopening and asking again make no call.
	if body := a.htmxGet(path).Body.String(); !strings.Contains(body, "Adds the &lt;index&gt; page.") || strings.Contains(body, "Summarize with Claude Haiku") {
		t.Fatalf("reopened popup: %s", body)
	}
	a.htmxPost(path + "/summary")
	if rec := a.post(path+"/summary", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path {
		t.Fatalf("no-JS summary: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := len(e.fake.Calls()); n != 4 {
		t.Fatalf("cached summary called the model again: %d calls", n)
	}

	// A commit that only changes run records offers no summary and never
	// calls the model; its parent is a link.
	m := e.srv.repos.Manager()
	rec2, err := m.Save(t.Context(), gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}, gitrepo.Commit{Branch: "agentflow/run-2",
		Dir: ".agentflow/runs/2", Files: []gitrepo.File{{Name: "output.md", Content: []byte("x\n")}}, Message: "records"})
	if err != nil {
		t.Fatal(err)
	}
	rpath := "/projects/" + itoa(pid) + "/commits/" + rec2.Commit
	if body := a.htmxGet(rpath).Body.String(); strings.Contains(body, "Summarize with Claude Haiku") || !strings.Contains(body, "Only run records under") ||
		!strings.Contains(body, `hx-get="/projects/`+itoa(pid)+`/commits/`+sha+`"`) {
		t.Fatalf("records-only popup: %s", body)
	}
	if body := a.htmxPost(rpath + "/summary").Body.String(); !strings.Contains(body, "only changes Copperforge&#39;s run records") {
		t.Fatalf("records-only summary: %s", body)
	}
	if n := len(e.fake.Calls()); n != 4 {
		t.Fatalf("records-only commit called the model: %d calls", n)
	}

	// Every attempt's tokens are on the Cost tab.
	cost := a.get("/projects/" + itoa(pid) + "/cost").Body.String()
	if !strings.Contains(cost, "commit summaries") {
		t.Fatalf("cost tab: %s", cost)
	}
	ct, err := e.srv.loadCostTab(t.Context(), mustProject(t, e, pid))
	if err != nil || ct.Summaries.USD <= 0 || ct.Total.USD < ct.Summaries.USD {
		t.Fatalf("cost: %+v %v", ct.Summaries, err)
	}
	usage, _ := e.store.ProjectCommitSummaryUsage(t.Context(), pid)
	if len(usage) != 1 || usage[0].Input != 2010 || usage[0].Output != 2100 {
		t.Fatalf("usage: %+v", usage)
	}

	// Portal users cannot see commits or ask for summaries.
	if rec := a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "project": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create user: %d", rec.Code)
	}
	u := e.userLogin("alice", userPassword)
	if rec := u.get(path); rec.Code == http.StatusOK {
		t.Fatalf("portal user saw a commit: %d", rec.Code)
	}
	if rec := u.post(path+"/summary", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("portal user summary: %d", rec.Code)
	}
	if n := len(e.fake.Calls()); n != 4 {
		t.Fatalf("calls after portal attempts: %d", n)
	}
}

func mustProject(t *testing.T, e *testEnv, id int64) store.Project {
	t.Helper()
	p, err := e.store.GetProject(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
