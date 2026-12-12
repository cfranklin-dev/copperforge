package store

import (
	"context"
	"errors"
	"testing"
)

func TestNotifyTargets(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p1, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	p2, _ := s.CreateProject(ctx, Project{Name: "Two", DefaultBranch: "main"})

	if _, ok, err := s.ResolveNotifyTarget(ctx, p1); ok || err != nil {
		t.Fatalf("nothing configured: %v %v", ok, err)
	}
	if err := s.SaveNotifyTarget(ctx, NotifyTarget{Kind: "ntfy", URL: "https://ntfy.sh/a", Events: []string{"run.failed"}}); err != nil {
		t.Fatal(err)
	}
	tg, ok, err := s.ResolveNotifyTarget(ctx, p1)
	if !ok || err != nil || tg.ProjectID != 0 || !tg.Wants("run.failed") || tg.Wants("run.succeeded") {
		t.Fatalf("global: %+v %v %v", tg, ok, err)
	}
	// A project override wins; "off" silences.
	if err := s.SaveNotifyTarget(ctx, NotifyTarget{ProjectID: p1, Kind: "gotify", URL: "https://g", Token: "t",
		Events: []string{"run.succeeded", "run.awaiting_approval"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveNotifyTarget(ctx, NotifyTarget{ProjectID: p2, Kind: "off"}); err != nil {
		t.Fatal(err)
	}
	if tg, ok, _ := s.ResolveNotifyTarget(ctx, p1); !ok || tg.Kind != "gotify" || tg.Token != "t" || len(tg.Events) != 2 {
		t.Fatalf("override: %+v", tg)
	}
	if _, ok, _ := s.ResolveNotifyTarget(ctx, p2); ok {
		t.Fatal("off override still notifies")
	}
	// Removing the override falls back to global; deleting a project drops its override.
	if err := s.DeleteNotifyTarget(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if tg, ok, _ := s.ResolveNotifyTarget(ctx, p2); !ok || tg.Kind != "ntfy" {
		t.Fatalf("fallback: %+v", tg)
	}
	if err := s.DeleteProject(ctx, p1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNotifyTarget(ctx, p1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("override survived its project: %v", err)
	}
}
