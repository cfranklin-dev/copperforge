package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestMergeRefreshesContext checks issue #78: a merge step recalculates the
// project context from the merged local branch, and the project's next
// queued run waits until that analysis is over.
func TestMergeRefreshesContext(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "old context"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	deliver, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Deliver"}, []store.Step{
		{Name: "Implement", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit},
		{Name: "Merge", Kind: store.StepMerge},
	})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Next"},
		[]store.Step{{Name: "Work", AgentID: aid, PromptTemplate: "{{.Input}}"}})

	release := make(chan struct{})
	analyses := make(chan llm.Request, 1)
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == analyze.Model:
			analyses <- req
			<-release
			return llm.Result{Text: "<description>Shop</description>\n<context>\n# Shop\n\nNow has cart.go.\n</context>", StopReason: "end_turn"}, nil
		case req.RunTool != nil && len(req.Tools) > 0:
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"cart.go","content":"package cart\n"}`)})
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "Done.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "ok", StopReason: "end_turn"}, nil
	}
	first, _ := e.store.CreateRun(ctx, deliver, "manual", "add a cart")
	second, _ := e.store.CreateRun(ctx, next, "manual", "next")
	e.startEngine()
	e.waitRun(first, store.RunSucceeded)

	var req llm.Request
	select {
	case req = <-analyses:
	case <-time.After(30 * time.Second):
		t.Fatal("no analysis after the merge")
	}
	if !strings.Contains(req.Prompt, "cart.go") {
		t.Fatal("analysis did not read the merged local branch")
	}
	rs, _ := e.store.ListRunSteps(ctx, first)
	if !strings.Contains(rs[2].Output, "recalculating the project context") {
		t.Fatalf("merge step output: %q", rs[2].Output)
	}

	// The next run waits while the context is recalculated.
	time.Sleep(100 * time.Millisecond)
	if r, _ := e.store.GetRun(ctx, second); r.Status != store.RunQueued {
		t.Fatalf("second run %s during the analysis", r.Status)
	}
	if page := a.get("/runs/" + itoa(second)).Body.String(); !strings.Contains(page, "Waiting for the project context to be recalculated") {
		t.Fatal("run page does not say why the run waits")
	}
	close(release)
	e.waitRun(second, store.RunSucceeded)
	if p := e.waitAnalysis(pid); p.AnalysisStatus != store.AnalysisDone || !strings.Contains(p.Context, "Now has cart.go.") {
		t.Fatalf("project after refresh: %q %q", p.AnalysisStatus, p.Context)
	}
	// The second run's step got the new context.
	calls := e.fake.Calls()
	if last := calls[len(calls)-1]; !strings.Contains(last.System, "Now has cart.go.") {
		t.Fatal("next run did not use the recalculated context")
	}

	// A merge on the Branches tab refreshes it too: the run branch gained
	// the run records after its merge step, so merging it again merges them.
	rec := a.post("/projects/"+itoa(pid)+"/branches/merge", url.Values{"branch": {"agentflow/run-" + itoa(first)}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("branch merge: %d", rec.Code)
	}
	select {
	case <-analyses:
	case <-time.After(30 * time.Second):
		t.Fatal("no analysis after the Branches tab merge")
	}
	e.waitAnalysis(pid)
	// Merging it once more is a no-op and starts nothing.
	n := len(e.fake.Calls())
	a.post("/projects/"+itoa(pid)+"/branches/merge", url.Values{"branch": {"agentflow/run-" + itoa(first)}, "confirm": {"yes"}})
	time.Sleep(50 * time.Millisecond)
	if len(e.fake.Calls()) != n {
		t.Fatal("an already-merged branch started an analysis")
	}
}

// TestFailedRefreshReleasesQueue checks that a failing context refresh keeps
// the old context and lets queued runs go on.
func TestFailedRefreshReleasesQueue(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "old context"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Work"},
		[]store.Step{{Name: "Work", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.Model.ID == analyze.Model {
			return llm.Result{Text: "partial", StopReason: "max_tokens"}, nil
		}
		return llm.Result{Text: "ok", StopReason: "end_turn"}, nil
	}
	// An empty local repository: the refresh fails fast.
	if note := e.srv.refreshContextAfterMerge(ctx, pid, "a test"); note == "" {
		t.Fatal("refresh not started")
	}
	runID, _ := e.store.CreateRun(ctx, wid, "manual", "x")
	e.startEngine()
	e.waitRun(runID, store.RunSucceeded)
	if p := e.waitAnalysis(pid); p.AnalysisStatus != store.AnalysisFailed || p.Context != "old context" {
		t.Fatalf("project: %q %q", p.AnalysisStatus, p.Context)
	}
}
