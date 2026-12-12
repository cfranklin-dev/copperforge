package store

import (
	"context"
	"errors"
	"testing"
)

// TestGlobalWorkflows checks issue #122 at the store level: a global
// workflow is found by key, cannot be deleted or renamed, can be disabled
// (only it), and a disabled workflow starts no runs or reruns.
func TestGlobalWorkflows(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	steps := []Step{{Name: "Code", AgentID: aid, PromptTemplate: "{{.Input}}"}}
	gid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Bug fix", GlobalKey: GlobalBugFix}, steps)
	if err != nil {
		t.Fatal(err)
	}
	oid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Mine"}, steps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Bug fix 2", GlobalKey: GlobalBugFix}, steps); !errors.Is(err, ErrConflict) {
		t.Fatalf("second global row with the same key: %v", err)
	}

	g, err := s.GlobalWorkflow(ctx, pid, GlobalBugFix)
	if err != nil || g.ID != gid || !g.IsGlobal() || g.Disabled {
		t.Fatalf("GlobalWorkflow = %+v, %v", g, err)
	}
	if _, err := s.GlobalWorkflow(ctx, pid, GlobalFeature); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing key: %v", err)
	}

	if err := s.DeleteWorkflow(ctx, gid); !errors.Is(err, ErrGlobalWorkflow) {
		t.Fatalf("delete global: %v", err)
	}
	if err := s.DeleteWorkflow(ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	other, _ := s.CreateProject(ctx, Project{Name: "Q", DefaultBranch: "main"})
	if err := s.UpdateWorkflow(ctx, Workflow{ID: gid, ProjectID: other, Name: "Renamed", Description: "x", CostCapUSD: 2}); err != nil {
		t.Fatal(err)
	}
	if g, _ = s.GetWorkflow(ctx, gid); g.Name != "Bug fix" || g.ProjectID != pid || g.Description != "" || g.CostCapUSD != 2 {
		t.Fatalf("global after update = %+v (only the spend cap may change)", g)
	}

	if err := s.SetWorkflowDisabled(ctx, oid, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disable an ordinary workflow: %v", err)
	}
	runID, err := s.CreateRun(ctx, gid, "manual", "first")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetWorkflowDisabled(ctx, gid, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, gid, "manual", "x"); !errors.Is(err, ErrWorkflowDisabled) {
		t.Fatalf("run of a disabled workflow: %v", err)
	}
	if _, err := s.CreateTicketRun(ctx, gid, 0, "x", nil); !errors.Is(err, ErrWorkflowDisabled) {
		t.Fatalf("ticket run of a disabled workflow: %v", err)
	}
	rs, _ := s.ListRunSteps(ctx, runID)
	if err := s.FinishRunStep(ctx, runID, rs[0].ID, StepResult{Status: StepFailed}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(ctx, runID, RunFailed, "boom", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRerun(ctx, Rerun{SourceRunID: runID, FromStepID: rs[0].ID}); !errors.Is(err, ErrWorkflowDisabled) {
		t.Fatalf("rerun of a disabled workflow: %v", err)
	}
	if err := s.SetWorkflowDisabled(ctx, gid, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateRun(ctx, gid, "manual", "again"); err != nil {
		t.Fatalf("run after enabling: %v", err)
	}

	// A clone is an ordinary, editable workflow.
	cid, err := s.CloneWorkflow(ctx, gid)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetWorkflow(ctx, cid); c.IsGlobal() {
		t.Fatalf("clone is global: %+v", c)
	}
}
