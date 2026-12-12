package store

import (
	"context"
	"errors"
	"testing"
)

// fixture creates a project and an agent for workflow tests.
func fixture(t *testing.T, s *Store) (projectID, agentID int64) {
	t.Helper()
	ctx := context.Background()
	pid, err := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	aid, err := s.CreateAgent(ctx, Agent{Name: "A", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 1000})
	if err != nil {
		t.Fatal(err)
	}
	return pid, aid
}

func stepNames(t *testing.T, s *Store, wid int64) []string {
	t.Helper()
	steps, err := s.ListSteps(context.Background(), wid)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for i, st := range steps {
		if st.Position != i+1 {
			t.Fatalf("positions not contiguous: %+v", steps)
		}
		out = append(out, st.Name)
	}
	return out
}

func TestWorkflowsAndSteps(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)

	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Deliver"}, []Step{
		{Name: "Plan", AgentID: aid, PromptTemplate: "{{.Input}}"},
		{Name: "Build", AgentID: aid, PromptTemplate: "{{.Previous}}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.GetWorkflow(ctx, wid)
	if err != nil || w.StepCount != 2 || len(w.WebhookToken) != 64 || w.ProjectName != "P" {
		t.Fatalf("workflow: %+v %v", w, err)
	}
	sid, err := s.CreateStep(ctx, Step{WorkflowID: wid, Name: "Review", AgentID: aid, PromptTemplate: "x", RequiresApproval: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateStep(ctx, Step{WorkflowID: wid, Name: "Review", AgentID: aid, PromptTemplate: "x"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate step name err = %v", err)
	}
	if err := s.MoveStep(ctx, wid, sid, -1); err != nil {
		t.Fatal(err)
	}
	if got := stepNames(t, s, wid); got[1] != "Review" || got[2] != "Build" {
		t.Fatalf("after move: %v", got)
	}
	if err := s.MoveStep(ctx, wid, sid, -1); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveStep(ctx, wid, sid, -1); err != nil { // already first: no-op
		t.Fatal(err)
	}
	if got := stepNames(t, s, wid); got[0] != "Review" {
		t.Fatalf("after second move: %v", got)
	}
	if err := s.DeleteStep(ctx, wid, sid); err != nil {
		t.Fatal(err)
	}
	if got := stepNames(t, s, wid); len(got) != 2 || got[0] != "Plan" {
		t.Fatalf("after delete: %v", got)
	}
	if err := s.DeleteAgent(ctx, aid); !errors.Is(err, ErrInUse) {
		t.Fatalf("deleting agent in use: err = %v", err)
	}
	old := w.WebhookToken
	if tok, err := s.RotateWebhookToken(ctx, wid); err != nil || tok == old {
		t.Fatalf("rotate: %v", err)
	}
	if err := s.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetWorkflow(ctx, wid); !errors.Is(err, ErrNotFound) {
		t.Fatal("workflow should cascade-delete with its project")
	}
}
