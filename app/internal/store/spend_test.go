package store

import (
	"context"
	"testing"
	"time"
)

// TestRunAndProjectUsage covers issue #92: a run's usage includes its
// sub-workflow runs, a project's usage is limited to the period, and the
// workflow's cap is snapshotted onto new runs.
func TestRunAndProjectUsage(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W", CostCapUSD: 2.5}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	subID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Sub"}, []Step{{Name: "S", AgentID: aid, PromptTemplate: "x"}})
	finish := func(runID int64, in int64) {
		steps, _ := s.ListRunSteps(ctx, runID)
		_ = s.StartRunStep(ctx, steps[0].ID, "p")
		if err := s.FinishRunStep(ctx, runID, steps[0].ID, StepResult{Status: StepSucceeded, Output: "o", ServedModel: "claude-opus-5-5",
			InputTokens: in, OutputTokens: 1}); err != nil {
			t.Fatal(err)
		}
	}
	runID, _ := s.CreateRun(ctx, wfID, "manual", "x")
	if r, _ := s.GetRun(ctx, runID); r.CostCapUSD != 2.5 {
		t.Fatalf("cap snapshot %v", r.CostCapUSD)
	}
	finish(runID, 100)
	steps, _ := s.ListRunSteps(ctx, runID)
	childID, err := s.CreateChildRun(ctx, subID, runID, steps[0].ID, "x")
	if err != nil {
		t.Fatal(err)
	}
	finish(childID, 50)
	other, _ := s.CreateRun(ctx, wfID, "manual", "y")
	finish(other, 1000)

	us, err := s.RunUsage(ctx, runID)
	if err != nil || len(us) != 1 || us[0].Input != 150 || us[0].Output != 2 || us[0].Model != "claude-opus-5-5" {
		t.Fatalf("run usage %+v %v", us, err)
	}
	us, _ = s.ProjectUsageSince(ctx, pid, time.Now().Add(-time.Hour))
	if len(us) != 1 || us[0].Input != 1150 {
		t.Fatalf("project usage %+v", us)
	}
	if us, _ = s.ProjectUsageSince(ctx, pid, time.Now().Add(time.Hour)); len(us) != 0 {
		t.Fatalf("future period usage %+v", us)
	}

	if err := s.SetProjectCostCap(ctx, pid, 20, "day"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, pid); p.CostCapUSD != 20 || p.CostCapPeriod != CostCapDay {
		t.Fatalf("project cap %+v", p)
	}
	now := time.Date(2026, 11, 22, 15, 4, 0, 0, time.UTC)
	if got := CostCapStart(CostCapDay, now); !got.Equal(time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("day start %v", got)
	}
	if got := CostCapStart(CostCapMonth, now); !got.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("month start %v", got)
	}

	// Retry discards a failed attempt's counters but keeps its spend.
	failed, _ := s.CreateRun(ctx, wfID, "manual", "z")
	fsteps, _ := s.ListRunSteps(ctx, failed)
	_ = s.StartRunStep(ctx, fsteps[0].ID, "p")
	_ = s.FinishRunStep(ctx, failed, fsteps[0].ID, StepResult{Status: StepFailed, ServedModel: "claude-opus-5-5", InputTokens: 70, OutputTokens: 3})
	_ = s.FinishRun(ctx, failed, RunFailed, "boom", StepSkipped)
	if err := s.RetryRun(ctx, failed); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.ListRunSteps(ctx, failed); st[0].InputTokens != 0 {
		t.Fatalf("retry kept the step counters: %+v", st[0])
	}
	if us, _ := s.RunUsage(ctx, failed); len(us) != 1 || us[0].Input != 70 || us[0].Output != 3 {
		t.Fatalf("retried run usage %+v", us)
	}
	if us, _ := s.ProjectUsageSince(ctx, pid, time.Now().Add(-time.Hour)); len(us) != 1 || us[0].Input != 1220 {
		t.Fatalf("project usage after retry %+v", us)
	}
	if us, _ := s.UsageSince(ctx, time.Now().Add(-time.Hour)); len(us) != 1 || us[0].Input != 1220 {
		t.Fatalf("balance usage after retry %+v", us)
	}
}
