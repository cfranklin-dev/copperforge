package store

import (
	"context"
	"testing"
)

// One run per project at a time (issue #21).
func TestClaimOneRunPerProject(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	other, err := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	steps := func() []Step {
		return []Step{{Name: "One", AgentID: aid, PromptTemplate: "{{.Input}}", RequiresApproval: true}}
	}
	w1, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "A"}, steps())
	w2, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "B"}, steps())
	w3, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: other, Name: "C"}, steps())
	r1, _ := s.CreateRun(ctx, w1, "manual", "1")
	r2, _ := s.CreateRun(ctx, w2, "manual", "2") // same project as r1
	r3, _ := s.CreateRun(ctx, w3, "manual", "3") // other project

	claim := func() int64 {
		t.Helper()
		id, ok, err := s.ClaimNextRun(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			return 0
		}
		return id
	}
	if id := claim(); id != r1 {
		t.Fatalf("first claim = %d, want %d", id, r1)
	}
	if id := claim(); id != r3 {
		t.Fatalf("second claim = %d, want %d (other project; %d must wait)", id, r3, r2)
	}
	if id := claim(); id != 0 {
		t.Fatalf("claimed %d while its project is busy", id)
	}
	if b, _ := s.BlockingRun(ctx, r2); b != r1 {
		t.Fatalf("BlockingRun = %d, want %d", b, r1)
	}

	// A run paused for approval still holds its project.
	st1, _ := s.ListRunSteps(ctx, r1)
	if err := s.PauseForApproval(ctx, r1, st1[0].ID); err != nil {
		t.Fatal(err)
	}
	if id := claim(); id != 0 {
		t.Fatalf("claimed %d while run %d awaits approval", id, r1)
	}
	// Approved runs resume ahead of older queued runs; finished runs free the project.
	if _, err := s.ApproveStep(ctx, r1); err != nil {
		t.Fatal(err)
	}
	if id := claim(); id != r1 {
		t.Fatalf("after approval claim = %d, want %d", id, r1)
	}
	if err := s.FinishRun(ctx, r1, RunSucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	if b, _ := s.BlockingRun(ctx, r2); b != 0 {
		t.Fatalf("BlockingRun after finish = %d", b)
	}
	if id := claim(); id != r2 {
		t.Fatalf("claim after finish = %d, want %d", id, r2)
	}
}

// A run resuming after approval is claimed before an older run of the same
// project that was retried while it was paused.
func TestClaimPrefersApprovedRun(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wid, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "One", AgentID: aid, PromptTemplate: "x", RequiresApproval: true},
	})
	old, _ := s.CreateRun(ctx, wid, "manual", "old")
	if id, _, _ := s.ClaimNextRun(ctx); id != old {
		t.Fatalf("claim = %d", id)
	}
	_ = s.FinishRun(ctx, old, RunFailed, "boom", StepSkipped)
	paused, _ := s.CreateRun(ctx, wid, "manual", "new")
	if id, _, _ := s.ClaimNextRun(ctx); id != paused {
		t.Fatalf("claim = %d", id)
	}
	steps, _ := s.ListRunSteps(ctx, paused)
	_ = s.PauseForApproval(ctx, paused, steps[0].ID)
	if err := s.RetryRun(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveStep(ctx, paused); err != nil {
		t.Fatal(err)
	}
	if id, _, _ := s.ClaimNextRun(ctx); id != paused {
		t.Fatalf("claim = %d, want the approved run %d", id, paused)
	}
}

// Repository changes (issue #23): latest write per path wins, and a step
// that starts again keeps its own uncommitted changes.
func TestRunChanges(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wid, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "One", AgentID: aid, PromptTemplate: "x", RepoAccess: RepoWrite},
		{Name: "Two", AgentID: aid, PromptTemplate: "y", RepoAccess: RepoRead},
	})
	wsteps, _ := s.ListSteps(ctx, wid)
	if wsteps[0].RepoAccess != RepoWrite || wsteps[1].RepoAccess != RepoRead {
		t.Fatalf("workflow steps = %+v", wsteps)
	}
	runID, _ := s.CreateRun(ctx, wid, "manual", "")
	steps, _ := s.ListRunSteps(ctx, runID)
	if steps[0].RepoAccess != RepoWrite || steps[1].RepoAccess != RepoRead {
		t.Fatalf("snapshot = %+v", steps)
	}
	one, two := steps[0].ID, steps[1].ID
	_ = s.AddRunChange(ctx, runID, one, "a.go", "v1", false)
	_ = s.AddRunChange(ctx, runID, one, "b.go", "b", false)
	_ = s.AddRunChange(ctx, runID, two, "a.go", "v2", false)
	_ = s.AddRunChange(ctx, runID, two, "b.go", "", true)
	pend, err := s.PendingChanges(ctx, runID)
	if err != nil || len(pend) != 2 || pend[0].Content != "v2" || pend[0].StepName != "Two" || !pend[1].Deleted {
		t.Fatalf("pending = %+v %v", pend, err)
	}
	// Step Two starts again after a restart or retry: its changes stay.
	if err := s.StartRunStep(ctx, two, "p"); err != nil {
		t.Fatal(err)
	}
	pend, _ = s.PendingChanges(ctx, runID)
	if len(pend) != 2 || pend[0].Content != "v2" || pend[0].RunStepID != two || !pend[1].Deleted {
		t.Fatalf("after restart = %+v", pend)
	}
}

// Commit steps have no agent (issue #19).
func TestCommitSteps(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "Edit", AgentID: aid, PromptTemplate: "x", RepoAccess: RepoWrite},
		{Name: "Commit", Kind: StepCommit, AgentID: aid, RequiresApproval: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateStep(ctx, Step{WorkflowID: wid, Name: "Commit 2", Kind: StepCommit, PromptTemplate: "msg"}); err != nil {
		t.Fatal(err)
	}
	steps, _ := s.ListSteps(ctx, wid)
	if len(steps) != 3 || steps[0].Kind != StepAgent || !steps[1].IsCommit() || steps[1].AgentID != 0 || steps[1].AgentName != "" || !steps[2].IsCommit() {
		t.Fatalf("steps = %+v", steps)
	}
	runID, err := s.CreateRun(ctx, wid, "manual", "")
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := s.ListRunSteps(ctx, runID)
	if len(rs) != 3 || !rs[1].IsCommit() || rs[1].Model != "" || !rs[1].RequiresApproval || rs[0].IsCommit() {
		t.Fatalf("run steps = %+v", rs)
	}
	// Agent steps can become commit steps and back.
	st := steps[2]
	st.Kind, st.AgentID = StepAgent, aid
	if err := s.UpdateStep(ctx, st); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetStep(ctx, wid, st.ID); got.IsCommit() || got.AgentID != aid {
		t.Fatalf("updated = %+v", got)
	}
}

// Queued runs wait while their project's context is recalculated (issue #78).
func TestClaimWaitsForAnalysis(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	other, _ := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})
	steps := []Step{{Name: "One", AgentID: aid, PromptTemplate: "{{.Input}}"}}
	w1, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "A"}, steps)
	w2, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: other, Name: "B"}, steps)
	r1, _ := s.CreateRun(ctx, w1, "manual", "1")
	r2, _ := s.CreateRun(ctx, w2, "manual", "2")
	if err := s.StartProjectAnalysis(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if id, ok, err := s.ClaimNextRun(ctx); err != nil || !ok || id != r2 {
		t.Fatalf("claim during analysis = %d %v %v, want the other project's run %d", id, ok, err, r2)
	}
	if _, ok, _ := s.ClaimNextRun(ctx); ok {
		t.Fatal("claimed a run of the project being analyzed")
	}
	if err := s.FailProjectAnalysis(ctx, pid, "boom"); err != nil {
		t.Fatal(err)
	}
	if id, ok, _ := s.ClaimNextRun(ctx); !ok || id != r1 {
		t.Fatalf("claim after analysis = %d %v, want %d", id, ok, r1)
	}
}
