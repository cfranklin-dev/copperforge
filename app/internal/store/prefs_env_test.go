package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"copperforge/internal/techprefs"
)

// TestProjectTechPrefs (issue #184): a project's fields over the
// instance's, and editing the project keeps them.
func TestProjectTechPrefs(t *testing.T) {
	s, ctx := newTestStore(t), context.Background()
	pid, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.TechPrefsNote(ctx, pid); got != "" {
		t.Fatalf("nothing set: %q", got)
	}
	_ = s.SetSetting(ctx, SettingTechPrefs, `{"language":"Go","database":"SQLite"}`)
	if err := s.SetProjectTechPrefs(ctx, pid, techprefs.Prefs{"language": "Rust"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateProject(ctx, Project{ID: pid, Name: "Shop 2", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if got := s.TechPrefsNote(ctx, pid); got != "- Language: Rust\n- Database: SQLite" {
		t.Fatalf("project: %q", got)
	}
	if got := s.TechPrefsNote(ctx, 0); got != "- Language: Go\n- Database: SQLite" {
		t.Fatalf("instance: %q", got)
	}
	if err := s.SetProjectTechPrefs(ctx, 999, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}

// TestSwapEnvExampleNames (issue #185).
func TestSwapEnvExampleNames(t *testing.T) {
	s, ctx := newTestStore(t), context.Background()
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if old, err := s.SwapEnvExampleNames(ctx, pid, []string{"A", "B"}); err != nil || len(old) != 0 {
		t.Fatalf("first: %v %v", old, err)
	}
	if old, err := s.SwapEnvExampleNames(ctx, pid, []string{"B"}); err != nil || !slices.Equal(old, []string{"A", "B"}) {
		t.Fatalf("second: %v %v", old, err)
	}
	if old, _ := s.SwapEnvExampleNames(ctx, pid, nil); !slices.Equal(old, []string{"B"}) {
		t.Fatalf("third: %v", old)
	}
	if _, err := s.SwapEnvExampleNames(ctx, 999, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown project: %v", err)
	}
}
