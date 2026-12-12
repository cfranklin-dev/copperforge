package store

import (
	"context"
	"errors"
	"testing"
)

func TestProjectAnalysisLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Web", DefaultBranch: "main", Context: "docs dump"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.StartProjectAnalysis(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
	if err := s.StartProjectAnalysis(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := s.StartProjectAnalysis(ctx, id); !errors.Is(err, ErrConflict) {
		t.Fatalf("second start: %v", err)
	}

	// A failure keeps the context; a restart marks running analyses failed.
	if err := s.FailProjectAnalysis(ctx, id, "boom"); err != nil {
		t.Fatal(err)
	}
	p, _ := s.GetProject(ctx, id)
	if p.AnalysisStatus != AnalysisFailed || p.AnalysisError != "boom" || p.Context != "docs dump" || p.AnalyzedAt == nil {
		t.Fatalf("after failure: %+v", p)
	}
	if err := s.StartProjectAnalysis(ctx, id); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, id); p.AnalysisStatus != AnalysisRunning || p.AnalysisError != "" {
		t.Fatalf("restart did not clear the error: %+v", p)
	}
	if n, err := s.FailRunningAnalyses(ctx, "restarted"); err != nil || n != 1 {
		t.Fatalf("fail running: %d %v", n, err)
	}

	// Success replaces the context and fills only an empty description.
	if err := s.FinishProjectAnalysis(ctx, id, "written by Claude", "A web app."); err != nil {
		t.Fatal(err)
	}
	p, _ = s.GetProject(ctx, id)
	if p.AnalysisStatus != AnalysisDone || p.Context != "written by Claude" || p.Description != "A web app." || p.AnalysisError != "" {
		t.Fatalf("after success: %+v", p)
	}
	if err := s.FinishProjectAnalysis(ctx, id, "again", "Other."); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, id); p.Description != "A web app." || p.Context != "again" {
		t.Fatalf("description overwritten: %+v", p)
	}
}
