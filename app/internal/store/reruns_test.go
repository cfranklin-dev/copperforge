package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCreateRerun(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W", CostCapUSD: 3}, []Step{
		{Name: "Plan", AgentID: aid, PromptTemplate: "plan {{.Vars.mode}}"},
		{Name: "Build", AgentID: aid, PromptTemplate: "build", RepoAccess: RepoWrite},
		{Name: "Review", AgentID: aid, PromptTemplate: "review", RequiresApproval: true},
		{Name: "Commit", Kind: StepCommit},
	})
	if _, err := s.CreateVariable(ctx, Variable{WorkflowID: wfID, Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}); err != nil {
		t.Fatal(err)
	}
	src, _ := s.CreateRunWithVars(ctx, wfID, "manual", "the input", map[string]string{"mode": "full"})
	_, _, _ = s.ClaimNextRun(ctx)
	steps, _ := s.ListRunSteps(ctx, src)
	for i, st := range steps[:3] {
		_ = s.StartRunStep(ctx, st.ID, "prompt "+st.Name)
		if i == 1 {
			_ = s.AddRunChange(ctx, src, st.ID, "a.go", "v1", false)
			_ = s.AddRunChange(ctx, src, st.ID, "a.go", "v2", false)
			_ = s.AddRunChange(ctx, src, st.ID, "gone.md", "", true)
		}
		status := StepSucceeded
		if i == 2 {
			status = StepFailed
		}
		_ = s.FinishRunStep(ctx, src, st.ID, StepResult{Status: status, Output: "out " + st.Name, InputTokens: 100, OutputTokens: 10})
	}

	// Not while the run is active.
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[2].ID}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("active source: %v", err)
	}
	_ = s.FinishRun(ctx, src, RunFailed, "boom", StepSkipped)
	// Not past a failed step, nor from a step never reached.
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[3].ID}); !errors.Is(err, ErrInvalidState) || !strings.Contains(err.Error(), "Review") {
		t.Fatalf("past a failure: %v", err)
	}
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[2].ID, Vars: map[string]string{"mode": "huge"}}); !errors.Is(err, ErrInvalidVariable) {
		t.Fatalf("bad choice: %v", err)
	}
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[2].ID, Vars: map[string]string{"nope": "x"}}); !errors.Is(err, ErrInvalidVariable) {
		t.Fatalf("unknown variable: %v", err)
	}
	msg := "review it again, carefully"
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[3].ID - 0, Prompt: &msg}); err == nil {
		t.Fatal("prompt override on a commit step accepted")
	}

	id, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[2].ID, Prompt: &msg, Vars: map[string]string{"mode": "quick"}})
	if err != nil {
		t.Fatal(err)
	}
	if id <= src {
		t.Fatalf("rerun id %d", id)
	}
	r, _ := s.GetRun(ctx, id)
	if r.RerunOf != src || r.RerunFrom != 3 || r.Trigger != "manual" || r.Input != "the input" || r.Variables["mode"] != "quick" ||
		r.Status != RunQueued || r.CostCapUSD != 3 || r.InputTokens != 0 {
		t.Fatalf("rerun %+v", r)
	}
	ns, _ := s.ListRunSteps(ctx, id)
	if len(ns) != 4 {
		t.Fatalf("%d steps", len(ns))
	}
	for _, st := range ns[:2] {
		if !st.Copied || st.Status != StepSucceeded || st.Output != "out "+st.Name || st.InputTokens != 0 || st.Prompt != "prompt "+st.Name {
			t.Fatalf("copied step %+v", st)
		}
	}
	if ns[2].Copied || ns[2].Status != StepPending || ns[2].PromptOverride != msg || ns[2].Output != "" || !ns[2].RequiresApproval || ns[2].ApprovedAt != nil {
		t.Fatalf("rerun step %+v", ns[2])
	}
	if ns[3].Status != StepPending || ns[3].PromptOverride != "" {
		t.Fatalf("later step %+v", ns[3])
	}
	pend, _ := s.PendingChanges(ctx, id)
	if len(pend) != 2 || pend[0].Path != "a.go" || pend[0].Content != "v2" || pend[0].RunStepID != ns[1].ID || !pend[1].Deleted {
		t.Fatalf("carried changes %+v", pend)
	}
	// The source keeps its own.
	if p, _ := s.PendingChanges(ctx, src); len(p) != 2 {
		t.Fatalf("source changes %+v", p)
	}
	// The queued rerun cannot itself be rerun yet; deleting the source
	// unlinks it.
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: id, FromStepID: ns[0].ID}); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("rerun of a queued run: %v", err)
	}
	if _, err := s.db.W.ExecContext(ctx, `DELETE FROM runs WHERE id = ?`, src); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.GetRun(ctx, id); r.RerunOf != 0 {
		t.Fatalf("rerun_of after deleting the source: %d", r.RerunOf)
	}

}

// TestRerunRefusesCopiedSideEffects: a rerun cannot copy a commit, merge or
// close-ticket step that ran, but may start at one.
func TestRerunRefusesCopiedSideEffects(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Fix"}, []Step{
		{Name: "Edit", AgentID: aid, PromptTemplate: "x", RepoAccess: RepoWrite},
		{Name: "Commit", Kind: StepCommit},
		{Name: "Merge", Kind: StepMerge},
		{Name: "Close", Kind: StepCloseTicket},
	})
	src, _ := s.CreateRun(ctx, wfID, "ticket", "x")
	_, _, _ = s.ClaimNextRun(ctx)
	steps, _ := s.ListRunSteps(ctx, src)
	for _, st := range steps {
		_ = s.StartRunStep(ctx, st.ID, "p")
		_ = s.FinishRunStep(ctx, src, st.ID, StepResult{Status: StepSucceeded, Output: "ok"})
	}
	_ = s.FinishRun(ctx, src, RunSucceeded, "", "")
	for _, i := range []int{2, 3} {
		if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[i].ID}); !errors.Is(err, ErrInvalidState) || !strings.Contains(err.Error(), "Retry") {
			t.Fatalf("rerun from %s: %v", steps[i].Name, err)
		}
	}
	id, err := s.CreateRerun(ctx, Rerun{SourceRunID: src, FromStepID: steps[1].ID})
	if err != nil {
		t.Fatalf("rerun from the commit step: %v", err)
	}
	if r, _ := s.GetRun(ctx, id); r.Trigger != "ticket" || r.RerunOf != src {
		t.Fatalf("rerun keeps the source trigger: %+v", r)
	}
}
