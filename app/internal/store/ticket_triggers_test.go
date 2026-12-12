package store

import (
	"context"
	"errors"
	"testing"
)

func TestTicketTriggers(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p1, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	p2, _ := s.CreateProject(ctx, Project{Name: "Two", DefaultBranch: "main"})
	w1, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: p1, Name: "Fix"}, nil)
	w2, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: p2, Name: "Other"}, nil)

	if err := s.SetTicketTriggers(ctx, p1, map[string]int64{"bug": w1, "task": 0}); err != nil {
		t.Fatal(err)
	}
	got, err := s.TicketTriggers(ctx, p1)
	if err != nil || len(got) != 1 || got["bug"].WorkflowID != w1 || got["bug"].WorkflowName != "Fix" {
		t.Fatalf("triggers: %+v %v", got, err)
	}
	if tr, err := s.TicketTriggerFor(ctx, p1, "bug"); err != nil || tr.WorkflowID != w1 {
		t.Fatalf("trigger for bug: %+v %v", tr, err)
	}
	if _, err := s.TicketTriggerFor(ctx, p1, "feature"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unmapped type: %v", err)
	}

	// Another project's workflow and unknown types are rejected and change nothing.
	if err := s.SetTicketTriggers(ctx, p1, map[string]int64{"bug": w2}); !errors.Is(err, ErrInvalidTicketTrigger) {
		t.Fatalf("foreign workflow: %v", err)
	}
	if err := s.SetTicketTriggers(ctx, p1, map[string]int64{"spam": w1}); !errors.Is(err, ErrInvalidTicketTrigger) {
		t.Fatalf("unknown type: %v", err)
	}
	if tr, err := s.TicketTriggerFor(ctx, p1, "bug"); err != nil || tr.WorkflowID != w1 {
		t.Fatalf("trigger changed by a rejected save: %+v %v", tr, err)
	}

	// Deleting the workflow removes its triggers.
	if err := s.DeleteWorkflow(ctx, w1); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.TicketTriggers(ctx, p1); len(got) != 0 {
		t.Fatalf("trigger survived its workflow: %+v", got)
	}
}
