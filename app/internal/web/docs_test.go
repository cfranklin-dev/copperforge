package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestRenderMarkdownSafe checks that the Docs tab's renderer escapes raw
// HTML, drops unsafe links and images, and cannot be broken out of an
// attribute, while rendering the supported subset.
func TestRenderMarkdownSafe(t *testing.T) {
	src := "# API\n\nUse `GET /items?a=1&b=2` **now** and *soon*.\n\n" +
		"<script>alert(1)</script>\n\n" +
		"<img src=x onerror=alert(1)>\n\n" +
		"[bad](javascript:alert(1)) [bad2](javascript:alert`1`) [data](data:text/html,x) " +
		"[quote](https://ex.com/\"onmouseover=\"alert(1)) [ok](https://ex.com/a?b=1&c=2) [**em**](https://ex.com/**x**) __init__\n\n" +
		"![img](https://ex.com/i.png)\n\n" +
		"- one\n- two <b>\n\n1. first\n2. second\n\n" +
		"| Method | Path |\n|---|---|\n| GET | `/x` |\n\n" +
		"```\n<html>\"code\"</html>\n```\n\n> quoted <i>\n\n---\n"
	out := string(renderMarkdown(src))
	for _, bad := range []string{"i.png", "<script", "<img", "<b>", "<i>", "<html>", "href=\"javascript", "href=\"data:", `"onmouseover`, "onerror=alert(1)>"} {
		if strings.Contains(out, bad) {
			t.Errorf("output contains %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"<h2>API</h2>", "<code>GET /items?a=1&amp;b=2</code>", "<strong>now</strong>", "<em>soon</em>",
		"&lt;script&gt;alert(1)&lt;/script&gt;", `<a href="https://ex.com/a?b=1&amp;c=2" rel="noopener noreferrer nofollow" hx-boost="false">ok</a>`,
		`<a href="https://ex.com/**x**" rel="noopener noreferrer nofollow" hx-boost="false"><strong>em</strong></a> __init__`, "<li>one</li>", "<li>two &lt;b&gt;</li>", "<ol>", "<th>Method</th>", "<td><code>/x</code></td>",
		"<pre><code>&lt;html&gt;&#34;code&#34;&lt;/html&gt;</code></pre>", "<blockquote><p>quoted &lt;i&gt;</p>\n</blockquote>", "<hr>"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRenderMarkdownLarge checks that hostile input stays linear: deep
// quote nesting and long list items render quickly.
func TestRenderMarkdownLarge(t *testing.T) {
	start := time.Now()
	out := renderMarkdown(strings.Repeat(">", 200000) + " deep")
	if !strings.Contains(string(out), "<blockquote><p>deep</p>") || strings.Count(string(out), "<blockquote>") != 1 {
		t.Fatalf("deep quote: %.200s", out)
	}
	renderMarkdown("- item\n" + strings.Repeat("  more text\n", 100000))
	if d := time.Since(start); d > 20*time.Second {
		t.Fatalf("rendering took %s", d)
	}
}

// TestDocsRuns covers issues #105 and #180 end to end: merges queue no docs
// run by default; Regenerate publishes the documentation on the default
// branch, may write nothing else and starts no follow-ups; with automatic
// updates on, other merges queue one run.
func TestDocsRuns(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	deliver, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Deliver"}, []store.Step{
		{Name: "Implement", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit},
		{Name: "Merge", Kind: store.StepMerge},
	})
	if err != nil {
		t.Fatal(err)
	}
	tab := "/projects/" + itoa(pid) + "/docs"
	if body := a.get(tab).Body.String(); !strings.Contains(body, "No docs runs yet") || !strings.Contains(body, "docs/copperforge/api.md") || !strings.Contains(body, "Update after every merge") {
		t.Fatal("Docs tab without a workflow")
	}
	a.post(tab+"/regenerate", nil)
	wf, ok, _ := e.srv.findDocsWorkflow(ctx, pid)
	if !ok {
		t.Fatal("Regenerate did not create the docs workflow")
	}
	docsRuns := func() []store.Run {
		t.Helper()
		runs, err := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID})
		if err != nil {
			t.Fatal(err)
		}
		return runs
	}
	a.post(tab+"/regenerate", nil) // folds into the waiting run
	if runs := docsRuns(); len(runs) != 1 || runs[0].Trigger != store.TriggerDocs {
		t.Fatalf("regenerate runs: %+v", runs)
	}
	_ = e.store.FinishRun(ctx, docsRuns()[0].ID, store.RunCanceled, "test", store.StepSkipped)

	var version, analyses atomic.Int32
	write := func(ctx context.Context, req llm.Request, path, content string) llm.ToolResult {
		body, _ := json.Marshal(map[string]string{"path": path, "content": content})
		return req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: body})
	}
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		v := itoa(int64(version.Add(1)))
		switch {
		case strings.Contains(req.System, "technical writer"): // the built-in docs profile (issue #122)
			for _, path := range []string{"cart.go", "docs/copperforge/../x.md", "docs/copperforge.md"} {
				if r := write(ctx, req, path, "x"); !r.IsError {
					t.Errorf("a docs run wrote %s", path)
				}
			}
			body, _ := json.Marshal(map[string]string{"path": "cart.go"})
			if r := req.RunTool(ctx, llm.ToolCall{Name: repotools.DeleteFile, Input: body}); !r.IsError {
				t.Error("a docs run deleted cart.go")
			}
			r := write(ctx, req, "docs/copperforge/api.md", "# Shop API\n\n- `GET /cart` returns the cart <script>alert(1)</script> v"+v+"\n")
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "docs: document the cart API", StopReason: "end_turn"}, nil
		case req.Model.ID == analyze.Model:
			analyses.Add(1)
			return llm.Result{Text: "<description>Shop</description>\n<context>\n# Shop\n</context>", StopReason: "end_turn"}, nil
		default:
			r := write(ctx, req, "cart.go", "package cart // v"+v+"\n")
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "Done.", StopReason: "end_turn"}, nil
		}
	}
	e.startEngine()
	run := func() (store.Run, string) {
		t.Helper()
		id, _ := e.store.CreateRun(ctx, deliver, "manual", "add a cart")
		e.srv.engine.Notify()
		r := e.waitRun(id, store.RunSucceeded)
		steps, _ := e.store.ListRunSteps(ctx, id)
		return r, steps[2].Output
	}

	// Off by default.
	first, out := run()
	e.waitAnalysis(pid)
	if strings.Contains(out, "docs run") || len(docsRuns()) != 1 {
		t.Fatalf("a merge queued a docs run by default: %q", out)
	}

	// Regenerate publishes without a branch to merge, and nothing follows.
	before := analyses.Load()
	a.post(tab+"/regenerate", nil)
	docs := e.waitRun(docsRuns()[0].ID, store.RunSucceeded)
	if docs.MergeCommit == "" {
		t.Fatal("the docs run did not publish")
	}
	time.Sleep(50 * time.Millisecond)
	if analyses.Load() != before || len(docsRuns()) != 2 {
		t.Fatalf("publishing docs started %d analyses and %d docs runs", analyses.Load()-before, len(docsRuns())-2)
	}
	body := a.get(tab).Body.String()
	if !strings.Contains(body, "<h2>Shop API</h2>") || !strings.Contains(body, "<code>GET /cart</code>") ||
		!strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") || strings.Contains(body, "<script>alert(1)") {
		t.Fatal("Docs tab does not show the published docs safely")
	}
	if b, err := e.srv.repos.Manager().ReadFile(pid, "main", "cart.go"); err != nil || !strings.HasPrefix(string(b), "package cart") {
		t.Fatalf("cart.go after the docs run: %q %v", b, err)
	}
	if !strings.Contains(a.get(tab+"?page=user").Body.String(), "docs/copperforge/user.md") {
		t.Fatal("user guide page")
	}
	if rec := a.get(tab + "?page=nope"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown docs page: %d", rec.Code)
	}
	// The Info tab's last change is the delivery, not the docs run.
	if body := a.get("/projects/" + itoa(pid)).Body.String(); !strings.Contains(body, "Run #"+itoa(first.ID)+"</a>") {
		t.Fatal("last major change is not the delivery run")
	}

	// Turned on, a merge queues one run, pinned to the merged commit.
	a.post(tab+"/auto", url.Values{"on": {"1"}})
	if body := a.get(tab).Body.String(); !strings.Contains(body, "Stop updating after merges") {
		t.Fatal("automatic updates not on")
	}
	second, out := run()
	if !strings.Contains(out, "Queued docs run #") {
		t.Fatalf("merge step output: %q", out)
	}
	runs := docsRuns()
	if len(runs) != 3 || runs[0].RepoBase != second.MergeCommit {
		t.Fatalf("docs runs after the merge: %+v", runs)
	}
	e.waitRun(runs[0].ID, store.RunSucceeded)
	e.waitGit(runs[0].ID)
	time.Sleep(50 * time.Millisecond)
	if len(docsRuns()) != 3 {
		t.Fatal("a docs run started another")
	}
	// A manual run of the docs workflow is guarded too.
	manual, _ := e.store.CreateRun(ctx, wf.ID, "manual", "refresh")
	e.srv.engine.Notify()
	e.waitRun(manual, store.RunSucceeded)
	if note := e.srv.docsAfterMerge(ctx, pid, "a test", gitrepo.RunBranch(manual)); note != "" {
		t.Fatalf("manual docs run merge queued a docs run: %q", note)
	}
	a.post(tab+"/auto", url.Values{"on": {"0"}})
	if p, _ := e.store.GetProject(ctx, pid); p.DocsAuto {
		t.Fatal("automatic updates still on")
	}
}

// TestNewProjectDocsWorkflow checks that a new project gets the docs
// workflow, run by the built-in Coder (issue #122).
func TestNewProjectDocsWorkflow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	if rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project: %d", rec.Code)
	}
	projects, _ := e.store.ListProjects(ctx)
	wf, ok, err := e.srv.findDocsWorkflow(ctx, projects[0].ID)
	if err != nil || !ok {
		t.Fatalf("docs workflow: %v %v", ok, err)
	}
	steps, _ := e.store.ListSteps(ctx, wf.ID)
	if len(steps) != 3 || steps[0].RepoAccess != store.RepoWrite || steps[1].Kind != store.StepCommit || steps[2].Kind != store.StepMerge || steps[0].RequiresApproval || steps[1].RequiresApproval {
		t.Fatalf("docs steps: %+v", steps)
	}
}

// TestDocsWorkflowUpgrade checks that a docs workflow from before issue #180,
// which only committed, gets the publish step on Regenerate, and that a
// disabled one says how to enable it.
func TestDocsWorkflowUpgrade(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	wf, err := e.srv.ensureDocsWorkflow(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := e.store.ListSteps(ctx, wf.ID)
	if err := e.store.ReplaceSteps(ctx, wf.ID, steps[:2]); err != nil {
		t.Fatal(err)
	}
	a.post("/projects/"+itoa(pid)+"/docs/regenerate", nil)
	if steps, _ = e.store.ListSteps(ctx, wf.ID); len(steps) != 3 || steps[2].Kind != store.StepMerge {
		t.Fatalf("steps after the upgrade: %+v", steps)
	}
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID})
	if len(runs) != 1 {
		t.Fatalf("runs: %+v", runs)
	}
	if rs, _ := e.store.ListRunSteps(ctx, runs[0].ID); len(rs) != 3 || rs[2].Kind != store.StepMerge {
		t.Fatalf("run steps: %+v", rs)
	}
	_ = e.store.FinishRun(ctx, runs[0].ID, store.RunCanceled, "test", store.StepSkipped)
	if err := e.store.SetWorkflowDisabled(ctx, wf.ID, true); err != nil {
		t.Fatal(err)
	}
	if f := flashOf(a.post("/projects/"+itoa(pid)+"/docs/regenerate", nil)); !strings.Contains(f, "enable it on the workflow page") {
		t.Fatalf("disabled: %q", f)
	}
}
