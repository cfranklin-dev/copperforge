package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/config"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

func withAPIKey(c *config.Config) { c.AnthropicAPIKey = "sk-test" }

// waitAnalysis waits for a project's analysis to stop running.
func (e *testEnv) waitAnalysis(id int64) store.Project {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		p, err := e.store.GetProject(context.Background(), id)
		if err == nil && p.AnalysisStatus != store.AnalysisRunning {
			return p
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("analysis of project %d still running", id)
	return store.Project{}
}

func TestImportWithClaudeAnalysis(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()

	// Importing goes to the import wizard (issue #170); the project's own
	// context analysis stays available, confirmed first: nothing is sent yet.
	src := docsRepo(t)
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + src}, "name": {"Shop"}})
	if rec.Code != http.StatusSeeOther || !strings.HasSuffix(rec.Header().Get("Location"), "/import") {
		t.Fatalf("import: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	loc := strings.TrimSuffix(rec.Header().Get("Location"), "/import") + "/analyze"
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("model called %d times before confirmation", n)
	}
	page := a.get(loc).Body.String()
	for _, want := range []string{"Claude Sonnet 5.5", "may require API usage credits", "replaces the current project context", `name="confirm" value="yes"`} {
		if !strings.Contains(page, want) {
			t.Errorf("confirmation page lacks %q", want)
		}
	}
	ps, _ := e.store.ListProjects(ctx)
	p := ps[0]

	// Posting without the confirmation field starts nothing.
	if rec := a.post(loc, url.Values{}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != loc || len(e.fake.Calls()) != 0 {
		t.Fatalf("unconfirmed: %d %q calls=%d", rec.Code, rec.Header().Get("Location"), len(e.fake.Calls()))
	}

	// Confirmed: Sonnet 5.5 with its persona reads the repository (issues #52, #60).
	release := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		<-release
		return llm.Result{Text: "<description>ignored</description>\n<context>\n# Shop\n\nWidgets store in Go.\n</context>", StopReason: "end_turn"}, nil
	}
	rec = a.post(loc, url.Values{"confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || strings.HasSuffix(rec.Header().Get("Location"), "/analyze") {
		t.Fatalf("confirm: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	projectURL := rec.Header().Get("Location")
	if body := a.get(projectURL).Body.String(); !strings.Contains(body, `hx-get="/projects/`+itoa(p.ID)+`/analysis"`) {
		t.Fatal("project page does not poll a running analysis")
	}
	// The status poll keeps polling while the analysis runs.
	if rec := a.get(projectURL + "/analysis"); rec.Code != http.StatusOK || rec.Header().Get("HX-Refresh") != "" ||
		!strings.Contains(rec.Body.String(), `id="analysis-status"`) || !strings.Contains(rec.Body.String(), `hx-get="/projects/`+itoa(p.ID)+`/analysis"`) {
		t.Fatalf("running poll: %d refresh=%q %s", rec.Code, rec.Header().Get("HX-Refresh"), rec.Body)
	}
	if rec := a.post(loc, url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "already running") {
		t.Fatalf("second start flash = %q", flashOf(rec))
	}
	close(release)
	p = e.waitAnalysis(p.ID)
	if p.AnalysisStatus != store.AnalysisDone || p.Context != "# Shop\n\nWidgets store in Go." || p.Description != "An online store for widgets." {
		t.Fatalf("after analysis: %+v", p)
	}
	calls := e.fake.Calls()
	if len(calls) != 1 {
		t.Fatalf("calls = %d", len(calls))
	}
	c := calls[0]
	if c.Model.ID != "claude-sonnet-5-5" || c.Effort != "medium" || c.SystemPrefix == "" || !strings.Contains(c.System, "Claude") || !strings.Contains(c.System, "<deployment_context>") ||
		!strings.Contains(c.Prompt, "AGENTS.md\nREADME.md\n</file_listing>") || !strings.Contains(c.Prompt, "Always run make test.") {
		t.Fatalf("request: model %s, prompt %q", c.Model.ID, c.Prompt)
	}
	if rec := a.get(projectURL + "/analysis"); rec.Code != http.StatusOK || rec.Header().Get("HX-Refresh") != "true" {
		t.Fatalf("status poll does not reload the page when done: %d", rec.Code)
	}
	if rec := a.get(projectURL); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Project context written by Claude") ||
		!strings.Contains(rec.Body.String(), "Widgets store in Go.") {
		t.Fatalf("project page does not show the finished analysis: %d", rec.Code)
	}

	// A failure keeps the context and is shown on the project page.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{}, errors.New("overloaded")
	}
	a.post(loc, url.Values{"confirm": {"yes"}})
	p = e.waitAnalysis(p.ID)
	if p.AnalysisStatus != store.AnalysisFailed || p.Context != "# Shop\n\nWidgets store in Go." || p.AnalysisError == "" {
		t.Fatalf("after failure: %+v", p)
	}
	if rec := a.get(projectURL); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "The repository analysis failed") ||
		!strings.Contains(rec.Body.String(), "overloaded") {
		t.Fatalf("project page does not show the failure: %d", rec.Code)
	}
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "<context>half", StopReason: "max_tokens"}, nil
	}
	a.post(loc, url.Values{"confirm": {"yes"}})
	if p = e.waitAnalysis(p.ID); p.AnalysisStatus != store.AnalysisFailed || !strings.Contains(p.AnalysisError, "token limit") || p.Context == "half" {
		t.Fatalf("max_tokens: %+v", p)
	}
}

func TestImportWithoutAnalysisAndNoKey(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword)
	a := e.authed()

	if body := a.get("/projects/import").Body.String(); !strings.Contains(body, "No Anthropic API key") {
		t.Fatal("import form does not warn about the missing API key")
	}
	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Shop"}})
	if rec.Code != http.StatusSeeOther || !strings.HasSuffix(rec.Header().Get("Location"), "/import") {
		t.Fatalf("import: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	loc := strings.TrimSuffix(rec.Header().Get("Location"), "/import")
	if body := a.get(loc + "/import").Body.String(); !strings.Contains(body, "No Anthropic API key") {
		t.Fatal("import page does not warn about the missing key")
	}
	// No API key: the confirmation page says so and starting is refused.
	if page := a.get(loc + "/analyze").Body.String(); !strings.Contains(page, "No Anthropic API key") {
		t.Fatal("confirmation page does not warn about the missing key")
	}
	if rec := a.post(loc+"/analyze", url.Values{"confirm": {"yes"}}); !strings.HasPrefix(flashOf(rec), "error|") {
		t.Fatalf("no key flash = %q", flashOf(rec))
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("model called %d times", n)
	}
}
