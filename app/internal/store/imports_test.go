package store

import (
	"context"
	"errors"
	"testing"
)

// TestImportLock checks issue #170: while a project's import is locked,
// only its Import runs start; unlocking lets the held runs go.
func TestImportLock(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	if _, err := s.GetImport(ctx, pid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no import yet: %v", err)
	}
	if err := s.CreateImport(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if !s.ImportLocked(ctx, pid) {
		t.Fatal("new import not locked")
	}
	w, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "A"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	held, _ := s.CreateRun(ctx, w, "manual", "held")
	imp, _ := s.CreateRun(ctx, w, TriggerImport, "import")
	if id, ok, _ := s.ClaimNextRun(ctx); !ok || id != imp {
		t.Fatalf("claimed %d (ok %v), want the import run %d", id, ok, imp)
	}
	_ = s.FinishRun(ctx, imp, RunSucceeded, "", "")
	if id, ok, _ := s.ClaimNextRun(ctx); ok {
		t.Fatalf("claimed %d while the import is locked", id)
	}
	if moved, _ := s.SetImportPhase(ctx, pid, ImportReady, ImportRework); moved {
		t.Fatal("moved from a phase it was not in")
	}
	if moved, _ := s.SetImportPhase(ctx, pid, ImportAnalyzing, ImportConnect, ImportQuestions); !moved {
		t.Fatal("phase not moved")
	}
	i, _ := s.GetImport(ctx, pid)
	i.Locked, i.Phase, i.TestCommand = false, ImportDone, "go test ./..."
	if err := s.SaveImport(ctx, i); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetImport(ctx, pid); got.Locked || got.Phase != ImportDone || got.TestCommand != "go test ./..." {
		t.Fatalf("saved %+v", got)
	}
	if id, ok, _ := s.ClaimNextRun(ctx); !ok || id != held {
		t.Fatalf("held run not claimed after unlocking: %d %v", id, ok)
	}

	v := ImportVerification{ProjectID: pid, RunID: imp, Commit: "0123456789abcdef", Tests: TestsPassed, Deploy: DeploySucceeded, Passed: true}
	if _, err := s.AddImportVerification(ctx, v); err != nil {
		t.Fatal(err)
	}
	vs, _ := s.ImportVerifications(ctx, pid, 5)
	if len(vs) != 1 || !vs[0].Passed || vs[0].Short() != "0123456789ab" {
		t.Fatalf("verifications %+v", vs)
	}
	if n, _ := s.RunVerifications(ctx, imp); n != 1 {
		t.Fatalf("run verifications %d", n)
	}
	// Deleting the project removes its import.
	if err := s.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetImport(ctx, pid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("import kept after delete: %v", err)
	}
}

// TestImportRetrySettings: the confirm form's kept values and the ignore
// failing tests choice survive a save (issue #186).
func TestImportRetrySettings(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := fixture(t, s)
	if err := s.CreateImport(ctx, pid); err != nil {
		t.Fatal(err)
	}
	i, _ := s.GetImport(ctx, pid)
	if i.IgnoreTests || i.Settings != "" {
		t.Fatalf("new import: %+v", i)
	}
	i.IgnoreTests, i.Settings = true, "dev_port=8081&test_command=go+test"
	if err := s.SaveImport(ctx, i); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetImport(ctx, pid); !got.IgnoreTests || got.Settings != i.Settings {
		t.Fatalf("saved import: %+v", got)
	}
}
