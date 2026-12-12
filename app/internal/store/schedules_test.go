package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestSchedules(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	wid, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Nightly"}, nil)

	if _, err := s.GetSchedule(ctx, wid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no schedule yet: %v", err)
	}
	t0 := time.Date(2026, 11, 22, 3, 0, 0, 0, time.UTC)
	if err := s.SaveSchedule(ctx, Schedule{WorkflowID: wid, Spec: "daily 03:00", Input: "audit", Variables: map[string]string{"mode": "full"},
		Enabled: true, NextRunAt: &t0}); err != nil {
		t.Fatal(err)
	}
	sch, err := s.GetSchedule(ctx, wid)
	if err != nil || sch.Spec != "daily 03:00" || sch.Input != "audit" || sch.Variables["mode"] != "full" || !sch.Enabled ||
		sch.NextRunAt == nil || !sch.NextRunAt.Equal(t0) || sch.WorkflowName != "Nightly" || sch.ProjectID != pid {
		t.Fatalf("schedule: %+v %v", sch, err)
	}

	// Not due before its time, due at it.
	if due, _ := s.DueSchedules(ctx, t0.Add(-time.Minute)); len(due) != 0 {
		t.Fatalf("due early: %+v", due)
	}
	due, err := s.DueSchedules(ctx, t0)
	if err != nil || len(due) != 1 {
		t.Fatalf("due: %+v %v", due, err)
	}

	// Claiming moves the next run; a second claim at the same time fails.
	t1 := t0.Add(24 * time.Hour)
	if ok, err := s.ClaimSchedule(ctx, wid, t0, t1); !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, _ := s.ClaimSchedule(ctx, wid, t0, t1); ok {
		t.Fatal("claimed twice")
	}
	if err := s.SetScheduleResult(ctx, wid, 0, "boom"); err != nil {
		t.Fatal(err)
	}
	sch, _ = s.GetSchedule(ctx, wid)
	if !sch.NextRunAt.Equal(t1) || sch.LastRunAt == nil || !sch.LastRunAt.Equal(t0) || sch.LastError != "boom" {
		t.Fatalf("after claim: %+v", sch)
	}

	// Pausing clears the next run, so it is never due.
	if err := s.SetScheduleEnabled(ctx, wid, false, nil); err != nil {
		t.Fatal(err)
	}
	if due, _ := s.DueSchedules(ctx, t1.Add(time.Hour)); len(due) != 0 {
		t.Fatalf("paused schedule due: %+v", due)
	}
	// Saving again clears the error but keeps the last run.
	if err := s.SaveSchedule(ctx, Schedule{WorkflowID: wid, Spec: "every 6h", Enabled: true, NextRunAt: &t1}); err != nil {
		t.Fatal(err)
	}
	sch, _ = s.GetSchedule(ctx, wid)
	if sch.LastError != "" || sch.LastRunAt == nil || len(sch.Variables) != 0 || !sch.Enabled {
		t.Fatalf("after re-save: %+v", sch)
	}

	// The schedule goes with its workflow.
	if err := s.DeleteWorkflow(ctx, wid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSchedule(ctx, wid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("schedule survived its workflow: %v", err)
	}
}
