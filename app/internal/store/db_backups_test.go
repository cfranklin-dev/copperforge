package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestManagedDatabaseConfig covers the managed PostgreSQL settings
// (issue #127): off by default (migration 0054), saved and read back,
// on only for the single-container type, the list of projects with it on,
// and the deployment note agents read.
func TestManagedDatabaseConfig(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.CreateProject(ctx, Project{Name: "Blog", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.GetDeployConfig(ctx, id)
	if err != nil || c.Database || c.DBMajor != 0 || c.DatabaseOn() {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	n, err := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeProd, Docker: true}, "tok")
	if err != nil {
		t.Fatal(err)
	}
	c.Kind, c.Target, c.ProdNodeID, c.Database, c.DBMajor = DeployContainer, TargetNode, n.ID, true, 18
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	c, err = s.GetDeployConfig(ctx, id)
	if err != nil || !c.Database || c.DBMajor != 18 || !c.DatabaseOn() {
		t.Fatalf("saved: %+v %v", c, err)
	}
	if c.Kind = DeployStatic; c.DatabaseOn() {
		t.Fatal("a static site has no database")
	}
	// Another project of the static type with the box ticked is not listed.
	oc, _ := s.GetDeployConfig(ctx, other)
	oc.Kind, oc.Target, oc.Database, oc.DBMajor = DeployStatic, TargetNode, true, 17
	if err := s.SaveDeployConfig(ctx, oc); err != nil {
		t.Fatal(err)
	}
	list, err := s.DatabaseProjects(ctx)
	if err != nil || len(list) != 1 || list[0].ProjectID != id || list[0].ProjectName != "Shop" || list[0].DBMajor != 18 || list[0].NodeFor(EnvProd) != n.ID || list[0].NodeFor(EnvDev) != 0 {
		t.Fatalf("database projects: %+v %v", list, err)
	}
	if note := s.DeploymentNote(ctx, id); !containsAll(note, "PostgreSQL 18", "host db", "DATABASE_URL", "override the same names in .env") {
		t.Fatalf("note: %s", note)
	}
	c, _ = s.GetDeployConfig(ctx, id)
	c.Database = false
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.GetDeployConfig(ctx, id); c.Database || c.DBMajor != 18 {
		t.Fatalf("turned off keeps the version: %+v", c)
	}
	if note := s.DeploymentNote(ctx, id); note == "" || strings.Contains(note, "PostgreSQL") {
		t.Fatalf("note without the database: %s", note)
	}
	if list, _ := s.DatabaseProjects(ctx); len(list) != 0 {
		t.Fatalf("off: %+v", list)
	}
}

// TestDBBackups covers the last nightly backup per project and
// environment: upserted, listed, and removed with the project.
func TestDBBackups(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetDBBackup(ctx, id, EnvProd); !errors.Is(err, ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	day := time.Date(2026, 12, 1, 3, 10, 0, 0, time.UTC)
	if err := s.RecordDBBackup(ctx, DBBackup{ProjectID: id, Env: EnvProd, NodeID: 4, At: day, Error: "exit 1: boom"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDBBackup(ctx, DBBackup{ProjectID: id, Env: EnvProd, NodeID: 5, At: day.Add(10 * time.Minute), Detail: "Saved x.dump"}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordDBBackup(ctx, DBBackup{ProjectID: id, Env: EnvDev, NodeID: 6}); err != nil {
		t.Fatal(err)
	}
	b, err := s.GetDBBackup(ctx, id, EnvProd)
	if err != nil || b.NodeID != 5 || !b.OK() || b.Detail != "Saved x.dump" || !b.At.Equal(day.Add(10*time.Minute)) {
		t.Fatalf("replaced: %+v %v", b, err)
	}
	all, err := s.ListDBBackups(ctx, id)
	if err != nil || len(all) != 2 || all[EnvDev].NodeID != 6 || all[EnvDev].At.IsZero() {
		t.Fatalf("list: %+v %v", all, err)
	}
	if err := s.DeleteProject(ctx, id); err != nil {
		t.Fatal(err)
	}
	if all, err := s.ListDBBackups(ctx, id); err != nil || len(all) != 0 {
		t.Fatalf("after the project: %+v %v", all, err)
	}
}

// TestDeploymentActive covers the check the nightly backups make.
func TestDeploymentActive(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if on, err := s.DeploymentActive(ctx, id); err != nil || on {
		t.Fatalf("none: %v %v", on, err)
	}
	did, err := s.CreateDeployment(ctx, Deployment{ProjectID: id, Commit: "abc", Branch: "prod", Trigger: "manual", Target: TargetNode})
	if err != nil {
		t.Fatal(err)
	}
	if on, err := s.DeploymentActive(ctx, id); err != nil || !on {
		t.Fatalf("queued: %v %v", on, err)
	}
	if err := s.FinishDeployment(ctx, did, DeploySucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	if on, err := s.DeploymentActive(ctx, id); err != nil || on {
		t.Fatalf("finished: %v %v", on, err)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}
