package store

import (
	"context"
	"errors"
	"testing"
)

func TestRunLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	empty, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Empty"}, nil)
	if _, err := s.CreateRun(ctx, empty, "manual", "x"); !errors.Is(err, ErrNoSteps) {
		t.Fatalf("empty workflow err = %v", err)
	}
	wid, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "One", AgentID: aid, PromptTemplate: "{{.Input}}"},
		{Name: "Two", AgentID: aid, PromptTemplate: "{{.Previous}}", RequiresApproval: true},
	})
	runID, err := s.CreateRun(ctx, wid, "manual", "build it")
	if err != nil {
		t.Fatal(err)
	}
	// Snapshot: editing the agent afterwards does not change the run.
	a, _ := s.GetAgent(ctx, aid)
	a.Model = "claude-haiku-5-5"
	_ = s.UpdateAgent(ctx, a)

	steps, _ := s.ListRunSteps(ctx, runID)
	if len(steps) != 2 || steps[0].Model != "claude-opus-5-5" || !steps[1].RequiresApproval || steps[0].Status != StepPending {
		t.Fatalf("snapshot wrong: %+v", steps)
	}

	id, ok, err := s.ClaimNextRun(ctx)
	if err != nil || !ok || id != runID {
		t.Fatalf("claim: %d %v %v", id, ok, err)
	}
	if _, ok, _ := s.ClaimNextRun(ctx); ok {
		t.Fatal("claimed the same run twice")
	}
	_ = s.StartRunStep(ctx, steps[0].ID, "prompt")
	_ = s.SaveRunStepOutput(ctx, steps[0].ID, "partial")

	// Simulate a restart mid-step.
	if n, err := s.RequeueInterrupted(ctx); err != nil || n != 1 {
		t.Fatalf("requeue: %d %v", n, err)
	}
	steps, _ = s.ListRunSteps(ctx, runID)
	if steps[0].Status != StepPending || steps[0].Output != "" {
		t.Fatalf("interrupted step not reset: %+v", steps[0])
	}
	s.ClaimNextRun(ctx)
	_ = s.StartRunStep(ctx, steps[0].ID, "prompt")
	if err := s.FinishRunStep(ctx, runID, steps[0].ID, StepResult{Status: StepSucceeded, Output: "done", InputTokens: 10, OutputTokens: 4}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, runID, RunCanceled, "", StepCanceled); err != nil {
		t.Fatal(err)
	}
	r, _ := s.GetRun(ctx, runID)
	if r.Status != RunCanceled || r.InputTokens != 10 || r.OutputTokens != 4 || r.FinishedAt == nil || r.Active() {
		t.Fatalf("run: %+v", r)
	}
	steps, _ = s.ListRunSteps(ctx, runID)
	if steps[0].Status != StepSucceeded || steps[1].Status != StepCanceled {
		t.Fatalf("final steps: %s %s", steps[0].Status, steps[1].Status)
	}
	list, _ := s.ListRuns(ctx, RunFilter{Status: "canceled"})
	if len(list) != 1 {
		t.Fatalf("filter: %d", len(list))
	}
	stats, err := s.GetRunStats(ctx)
	if err != nil || stats.InputTokens != 10 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
}

func TestRunIDsAreNeverReused(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	steps := []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}}
	keep, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Keep"}, steps)
	drop, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Drop"}, steps)
	first, _ := s.CreateRun(ctx, keep, "manual", "")
	last, err := s.CreateRun(ctx, drop, "manual", "")
	if err != nil || last != first+1 {
		t.Fatalf("ids %d %d %v", first, last, err)
	}
	// Deleting the workflow removes the highest run; its ID must not come back.
	if err := s.DeleteWorkflow(ctx, drop); err != nil {
		t.Fatal(err)
	}
	next, err := s.CreateRun(ctx, keep, "manual", "")
	if err != nil || next != last+1 {
		t.Fatalf("next id = %d, want %d (%v)", next, last+1, err)
	}
}

// TestRunStepActions checks that action summaries are appended only while a
// step runs and reset when it restarts (issue #62).
func TestRunStepActions(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	runID, err := s.CreateRun(ctx, wfID, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := s.ListRunSteps(ctx, runID)
	sid := steps[0].ID
	if err := s.AddRunStepAction(ctx, sid, "ignored while pending"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartRunStep(ctx, sid, "p"); err != nil {
		t.Fatal(err)
	}
	_ = s.AddRunStepAction(ctx, sid, "First.")
	_ = s.AddRunStepAction(ctx, sid, "Second\nline.")
	steps, _ = s.ListRunSteps(ctx, runID)
	if steps[0].Actions != "First.\nSecond line." || steps[0].LatestAction() != "Second line." {
		t.Fatalf("actions %q", steps[0].Actions)
	}
	_ = s.StartRunStep(ctx, sid, "p")
	steps, _ = s.ListRunSteps(ctx, runID)
	if steps[0].Actions != "" {
		t.Fatalf("actions not reset: %q", steps[0].Actions)
	}
}

// TestProjectWorkingAgents checks that only running agent steps of running
// runs are listed, with their latest action (issue #63).
func TestProjectWorkingAgents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	runID, _ := s.CreateRun(ctx, wfID, "manual", "x")
	if got, _ := s.ProjectWorkingAgents(ctx, pid); len(got) != 0 {
		t.Fatalf("queued run listed: %+v", got)
	}
	if _, _, err := s.ClaimNextRun(ctx); err != nil {
		t.Fatal(err)
	}
	steps, _ := s.ListRunSteps(ctx, runID)
	_ = s.StartRunStep(ctx, steps[0].ID, "p")
	_ = s.AddRunStepAction(ctx, steps[0].ID, "Reading.")
	_ = s.AddRunStepAction(ctx, steps[0].ID, "Writing.")
	got, err := s.ProjectWorkingAgents(ctx, pid)
	if err != nil || len(got) != 1 || got[0].Action != "Writing." || got[0].StepName != "One" || got[0].RunID != runID {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// TestGetRunStepOutput checks the single-row step reads used by the design
// site and preview handlers (issue #85), scoped to the run.
func TestGetRunStepOutput(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	runID, _ := s.CreateRun(ctx, wfID, "manual", "x")
	other, _ := s.CreateRun(ctx, wfID, "manual", "y")
	steps, _ := s.ListRunSteps(ctx, runID)
	sid := steps[0].ID
	_ = s.StartRunStep(ctx, sid, "p")
	if err := s.FinishRunStep(ctx, runID, sid, StepResult{Status: StepSucceeded, Output: "the output"}); err != nil {
		t.Fatal(err)
	}
	if status, out, err := s.GetRunStepOutput(ctx, runID, sid); err != nil || status != StepSucceeded || out != "the output" {
		t.Fatalf("got %q %q %v", status, out, err)
	}
	if status, err := s.RunStepStatus(ctx, runID, sid); err != nil || status != StepSucceeded {
		t.Fatalf("status %q %v", status, err)
	}
	if _, _, err := s.GetRunStepOutput(ctx, other, sid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("step of another run: %v", err)
	}
	if _, err := s.RunStepStatus(ctx, runID, sid+100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing step: %v", err)
	}
}

// TestCreateResolveRun checks issue #102: a resolver run has trigger
// "resolve" and its repository base pinned from the start.
func TestCreateResolveRun(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "C", Kind: StepCommit}})
	if err != nil {
		t.Fatal(err)
	}
	base := "4f2a9c0d1e2b3a4f5c6d7e8f9a0b1c2d3e4f5a6b"
	id, err := s.CreateResolveRun(ctx, wid, "resolve it", nil, base)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.GetRun(ctx, id)
	if err != nil || r.Trigger != TriggerResolve || r.RepoBase != base || r.Status != RunQueued {
		t.Fatalf("run: %+v %v", r, err)
	}
	if other, _ := s.CreateRun(ctx, wid, "manual", "x"); other != 0 {
		if r, _ := s.GetRun(ctx, other); r.RepoBase != "" {
			t.Fatalf("manual run has a base: %q", r.RepoBase)
		}
	}
}
