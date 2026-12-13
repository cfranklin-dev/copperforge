package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestEnvOff checks issue #194: an environment that is off takes only
// deployments that turn it on, and a running deployment refuses the switch.
func TestEnvOff(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnvOff(ctx, pid, EnvProd, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("off without deployment settings: %v", err)
	}
	if err := s.SetDevParked(ctx, pid, true); err != nil { // creates the settings row
		t.Fatal(err)
	}
	cfg := func() DeployConfig {
		c, err := s.GetDeployConfig(ctx, pid)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := cfg(); !c.Stopped(EnvDev) || c.Off(EnvDev) || c.Stopped(EnvProd) {
		t.Fatalf("parked: %+v", c)
	}
	if err := s.SetEnvOff(ctx, pid, EnvProd, true); err != nil {
		t.Fatal(err)
	}
	d := Deployment{ProjectID: pid, Commit: "abc", Env: EnvProd, Trigger: TriggerManual}
	if _, err := s.CreateDeployment(ctx, d); !errors.Is(err, ErrEnvOff) {
		t.Fatalf("automatic deployment: %v", err)
	}
	d.TurnOn = true
	id, err := s.CreateDeployment(ctx, d)
	if err != nil || cfg().Off(EnvProd) {
		t.Fatalf("redeploy: %v, off %v", err, cfg().Off(EnvProd))
	}
	if err := s.SetEnvOff(ctx, pid, EnvProd, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("off during a deployment: %v", err)
	}
	now := time.Now()
	h := AppHealth{ProjectID: pid, Env: EnvProd, State: HealthUp, Online: []string{"http://a"}, CheckedAt: now, ChangedAt: now}
	if saved, err := s.SaveAppHealth(ctx, h); saved || err != nil {
		t.Fatalf("health saved during a deployment: %v, %v", saved, err)
	}
	if err := s.FinishDeployment(ctx, id, DeploySucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	if saved, err := s.SaveAppHealth(ctx, h); !saved || err != nil {
		t.Fatalf("health: %v, %v", saved, err)
	}
	if got, err := s.GetAppHealth(ctx, pid, EnvProd); err != nil || got.State != HealthUp || len(got.Online) != 1 {
		t.Fatalf("health: %+v, %v", got, err)
	}
	// Turning dev on ends its parking; undoing that brings it back.
	before := cfg()
	if err := s.SetEnvOff(ctx, pid, EnvDev, false); err != nil || cfg().Stopped(EnvDev) {
		t.Fatalf("dev on: %v", err)
	}
	if err := s.RestoreEnvOff(ctx, before, EnvDev); err != nil || !cfg().DevParked {
		t.Fatalf("undo: %v", err)
	}
	if as, err := s.PendingApprovals(ctx, 0); err != nil || len(as) != 0 {
		t.Fatalf("approvals: %+v, %v", as, err)
	}
}
