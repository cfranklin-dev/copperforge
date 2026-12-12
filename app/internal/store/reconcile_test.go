package store

import (
	"context"
	"errors"
	"testing"

	"copperforge/internal/compose"
)

// TestReconcileLock checks issue #178: a reconcile locks the project like
// an import, replaces only a finished one, and its run's newest template
// proposal is the one it tests.
func TestReconcileLock(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	if err := s.StartReconcile(ctx, pid, "nonsense", "keep the API"); err != nil {
		t.Fatal(err)
	}
	i, _ := s.GetImport(ctx, pid)
	if !i.Reconcile() || !i.Locked || i.Phase != ImportAnalyzing || i.Scope != ReconcileMinimal || i.Notes != "keep the API" || !s.ReconcileLocked(ctx, pid) || !s.ImportLocked(ctx, pid) {
		t.Fatalf("started: %+v", i)
	}
	if err := s.StartReconcile(ctx, pid, ReconcileFull, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("second start: %v", err)
	}
	w, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "A"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	held, _ := s.CreateRun(ctx, w, "manual", "held")
	run, _ := s.CreateReconcileRun(ctx, w, "x", "")
	if id, ok, _ := s.ClaimNextRun(ctx); !ok || id != run {
		t.Fatalf("claimed %d, want the reconcile run %d", id, run)
	}
	tmpl, err := compose.AddPreset(compose.Template{}, compose.PresetApp, compose.PresetOptions{AppPort: 8080, ProdPort: 80, DevPort: 8081})
	if err != nil {
		t.Fatal(err)
	}
	prop, err := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, RunID: run, Source: ProposalFromRun, Spec: tmpl})
	if err != nil {
		t.Fatal(err)
	}
	i.RunID, i.Phase = run, ImportRework
	_ = s.SaveImport(ctx, i)
	if _, ok := s.ReconcileTemplate(ctx, pid); ok {
		t.Fatal("a run's proposal is used without the administrator")
	}
	if got, err := s.ReconcileRunProposal(ctx, i); err != nil || got.ID != prop {
		t.Fatalf("the run's proposal: %+v %v", got, err)
	}
	i.ProposalID = prop
	_ = s.SaveImport(ctx, i)
	if _, err := s.ReconcileRunProposal(ctx, i); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the adopted proposal is offered again: %v", err)
	}
	if got, ok := s.ReconcileTemplate(ctx, pid); !ok || got.JSON() != tmpl.JSON() {
		t.Fatalf("reconcile template: %v %s", ok, got.JSON())
	}
	i, _ = s.GetImport(ctx, pid)
	i.Locked, i.Phase = false, ImportDone
	_ = s.SaveImport(ctx, i)
	_ = s.FinishRun(ctx, run, RunSucceeded, "", "")
	if _, ok := s.ReconcileTemplate(ctx, pid); ok || s.ReconcileLocked(ctx, pid) {
		t.Fatal("a finished reconcile still counts")
	}
	if id, ok, _ := s.ClaimNextRun(ctx); !ok || id != held {
		t.Fatalf("held run not claimed: %d %v", id, ok)
	}
	if err := s.StartReconcile(ctx, pid, ReconcileFull, ""); err != nil {
		t.Fatal(err)
	}
	if i, _ = s.GetImport(ctx, pid); i.Scope != ReconcileFull || i.RunID != 0 || i.ProposalID != 0 {
		t.Fatalf("restarted: %+v", i)
	}
}
