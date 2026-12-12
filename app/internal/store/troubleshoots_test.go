package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestTroubleshoots covers deployment troubleshooting sessions (issue
// #114): one running per deployment, the actor, the log saved as it grows,
// finishing once, the latest session, restart cleanup and the usage on the
// Cost tab and in UsageSince.
func TestTroubleshoots(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "Site", DefaultBranch: "main"})
	did, err := s.CreateDeployment(ctx, Deployment{ProjectID: pid, Commit: strings.Repeat("a", 40), Branch: "prod", Trigger: TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTroubleshoot(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing deployment: %v", err)
	}
	if _, err := s.LatestTroubleshoot(ctx, did); !errors.Is(err, ErrNotFound) {
		t.Errorf("no session yet: %v", err)
	}
	id, err := s.CreateTroubleshoot(WithActor(ctx, Actor{Name: "Sam"}), did)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTroubleshoot(ctx, did); !errors.Is(err, ErrConflict) {
		t.Errorf("second running session: %v", err)
	}
	if err := s.SaveTroubleshootLog(ctx, id, "$ release"); err != nil {
		t.Fatal(err)
	}
	tr, err := s.LatestTroubleshoot(ctx, did)
	if err != nil || tr.ID != id || !tr.Running() || tr.Actor != "Sam" || tr.ProjectID != pid || tr.Log != "$ release" {
		t.Fatalf("running: %+v %v", tr, err)
	}
	tr.Status, tr.Report, tr.ModelUsage = TroubleshootSucceeded, "## Summary", ModelUsage{Model: "claude-opus-5-5", Input: 100, CacheRead: 5, CacheWrite: 3, Output: 20}
	if err := s.FinishTroubleshoot(ctx, tr); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishTroubleshoot(ctx, tr); !errors.Is(err, ErrNotFound) {
		t.Errorf("finished twice: %v", err)
	}
	got, _ := s.GetTroubleshoot(ctx, id)
	if got.Running() || got.Report != "## Summary" || got.FinishedAt == nil || got.Output != 20 {
		t.Errorf("finished: %+v", got)
	}
	u, err := s.ProjectDeploymentUsage(ctx, pid)
	if err != nil || len(u) != 1 || u[0].Input != 100 || u[0].CacheRead != 5 || u[0].CacheWrite != 3 || u[0].Output != 20 {
		t.Errorf("project usage: %+v %v", u, err)
	}
	all, err := s.UsageSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || len(all) != 1 || all[0].Model != "claude-opus-5-5" || all[0].Input != 100 {
		t.Errorf("usage since: %+v %v", all, err)
	}

	id2, err := s.CreateTroubleshoot(ctx, did)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.FailRunningTroubleshoots(ctx, "interrupted"); err != nil || n != 1 {
		t.Errorf("fail running: %d %v", n, err)
	}
	if tr, _ := s.LatestTroubleshoot(ctx, did); tr.ID != id2 || tr.Status != TroubleshootFailed || tr.Error != "interrupted" {
		t.Errorf("latest after restart: %+v", tr)
	}
}
