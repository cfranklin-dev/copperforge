package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestApprovalGateDiffs covers issue #93: at the approval gate before a
// commit step the run page shows an escaped unified diff per pending file
// with a Drop button, and the commit step commits only what remains.
func TestApprovalGateDiffs(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wfID, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix"}, []store.Step{
		{Name: "Edit", AgentID: aid, PromptTemplate: "go", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit, RequiresApproval: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		for _, in := range []string{`{"path":"web/page.html","content":"<script>alert(1)</script>\n"}`, `{"path":"notes.txt","content":"scratch\n"}`} {
			req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(in)})
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	runID, _ := e.store.CreateRun(ctx, wfID, "manual", "x")
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunAwaitingApproval)

	page := a.get("/runs/" + itoa(runID)).Body.String()
	for _, want := range []string{`class="diff-add">&#43;&lt;script&gt;alert(1)&lt;/script&gt;`, "@@ -0,0 &#43;1,1 @@", "Drop this change", `value="notes.txt"`} {
		if !strings.Contains(page, want) {
			t.Errorf("run page missing %q", want)

		}
	}
	if strings.Contains(page, "<script>alert") {
		t.Fatal("diff not escaped")
	}
	// Issue #113: the line spans are blocks, so the line break belongs inside
	// each span; a newline between two spans renders as a blank line.
	if !strings.Contains(page, "&lt;/script&gt;\n</span>") || !strings.Contains(page, "@@ -0,0 &#43;1,1 @@\n</span><span class=\"diff-add\"") {
		t.Error("diff lines do not end with their own newline inside the span")
	}
	if strings.Contains(page, "</span>\n<span class=\"diff-") {
		t.Error("newline text between diff line spans (double-spaced diff)")
	}

	rec := a.post("/runs/"+itoa(runID)+"/changes/drop", url.Values{"path": {"notes.txt"}})
	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusOK {
		t.Fatalf("drop: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post("/runs/"+itoa(runID)+"/changes/drop", url.Values{"path": {"notes.txt"}}); rec.Code != http.StatusConflict {
		t.Fatalf("second drop: %d", rec.Code)
	}
	if page := a.get("/runs/" + itoa(runID)).Body.String(); !strings.Contains(page, "Dropped by the reviewer: <code>notes.txt</code>") {
		t.Error("dropped change not listed")
	}
	if err := e.srv.engine.Approve(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	e.waitRun(runID, store.RunSucceeded)
	done, _ := e.store.CommittedChanges(ctx, runID)
	if len(done) != 1 || done[0].Path != "web/page.html" {
		t.Fatalf("committed %+v", done)
	}
	if _, err := e.srv.repos.Manager().ReadFile(pid, gitrepo.RunBranch(runID), "notes.txt"); err == nil {
		t.Fatal("dropped file reached the run branch")
	}
	// After the run, dropping is refused.
	if rec := a.post("/runs/"+itoa(runID)+"/changes/drop", url.Values{"path": {"web/page.html"}}); rec.Code != http.StatusConflict {
		t.Fatalf("drop after the run: %d", rec.Code)
	}
}
