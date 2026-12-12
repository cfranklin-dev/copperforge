package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestDeployConfig covers a project's deployment settings (issue #111):
// disabled defaults, secrets kept out of DeployConfig, saving settings
// without touching secrets, the cloud server (which clears the pinned host
// key), the global switch, and a missing project.
func TestDeployConfig(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Site", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.GetDeployConfig(ctx, id)
	if err != nil || c.Enabled || c.ProdBranch != "prod" || c.Target != TargetNode || c.Port != 22 || c.User != "root" || c.BlockOn != BlockMedium || c.KeySet || c.TokenSet {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	if on, err := s.DeploymentsEnabled(ctx); err != nil || on {
		t.Fatalf("global default: %v %v", on, err)
	}
	const priv, tok = "-----BEGIN OPENSSH PRIVATE KEY-----secret", "dop_v1_secret_token" // pragma: allowlist secret
	if err := s.SetDeployKey(ctx, id, priv, "ssh-ed25519 AAAA pub"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDeployAPIToken(ctx, id, tok); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDeployHostKey(ctx, id, "1.2.3.4:22 ssh-ed25519 AAAA"); err != nil {
		t.Fatal(err)
	}
	c.Enabled, c.Target, c.Host, c.DeployDir, c.BlockOn, c.ProdBranch = true, TargetDigitalOcean, "", "/opt/site", BlockCritical, "release"
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetDeployConfig(ctx, id)
	if !c.Enabled || !c.IsCloud() || !c.KeySet || !c.TokenSet || c.SSHPublicKey != "ssh-ed25519 AAAA pub" || c.HostKey == "" ||
		c.DeployDir != "/opt/site" || c.BlockOn != BlockCritical || c.ProdBranch != "release" {
		t.Fatalf("saved: %+v", c)
	}
	if raw, _ := json.Marshal(c); strings.Contains(string(raw), "secret") {
		t.Fatalf("DeployConfig carries a secret: %s", raw)
	}
	sec, err := s.DeploySecrets(ctx, id)
	if err != nil || sec.PrivateKey != priv || sec.APIToken != tok {
		t.Fatalf("secrets: %+v %v", sec, err)
	}
	if err := s.SetDeployServer(ctx, id, "12345", "203.0.113.7"); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.GetDeployConfig(ctx, id); c.ServerID != "12345" || c.Host != "203.0.113.7" || c.HostKey != "" || !c.Enabled {
		t.Fatalf("server: %+v", c)
	}
	if err := s.SaveDeployConfig(ctx, DeployConfig{ProjectID: 9999}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing project: %v", err)
	}
	if err := s.SetSetting(ctx, SettingDeployments, "true"); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.DeploymentsEnabled(ctx); !on {
		t.Fatal("global switch not on")
	}
	if err := s.DeleteProject(ctx, id); err != nil {
		t.Fatal(err)
	}
	if sec, _ := s.DeploySecrets(ctx, id); sec.PrivateKey != "" {
		t.Fatal("secrets survived the project")
	}
}

// TestDeployments covers the deployment history: one active deployment per
// project, phases, the review (and its usage), finish, cancel, the startup
// cleanup, reuse of a passed review and the last deployed commit.
func TestDeployments(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "Site", DefaultBranch: "main"})
	commit := strings.Repeat("a", 40)
	id, err := s.CreateDeployment(WithActor(ctx, Actor{Name: "Sam", UserID: 3}), Deployment{ProjectID: pid, Commit: commit, Branch: "prod", Trigger: TriggerPromote, Target: TargetSSH, Host: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateDeployment(ctx, Deployment{ProjectID: pid, Commit: commit, Branch: "prod", Trigger: TriggerManual}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second active deployment: %v", err)
	}
	d, err := s.GetDeployment(ctx, id)
	if err != nil || d.Status != DeployQueued || !d.Active() || d.Actor != "Sam" || d.Short() != commit[:10] || d.StartedAt != nil {
		t.Fatalf("created: %+v %v", d, err)
	}
	if err := s.SetDeploymentStatus(ctx, id, DeployReviewing, ""); err != nil {
		t.Fatal(err)
	}
	findings := []Finding{{Severity: "high", Title: "SQL injection", Location: "db.go:10"}}
	if err := s.RecordDeploymentReview(ctx, id, ReviewBlocked, "One problem.", findings, ModelUsage{Model: "claude-fable-5-2", Input: 100, Output: 20}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishDeployment(ctx, id, DeployBlocked, "blocked by the review", "log text"); err != nil {
		t.Fatal(err)
	}
	d, _ = s.GetDeployment(ctx, id)
	if d.Status != DeployBlocked || d.Active() || d.Badge() != RunAwaitingApproval || d.ReviewStatus != ReviewBlocked ||
		len(d.ReviewFindings) != 1 || d.ReviewFindings[0].Title != "SQL injection" || d.Log != "log text" || d.FinishedAt == nil || d.StartedAt == nil {
		t.Fatalf("finished: %+v", d)
	}
	if err := s.SetDeploymentStatus(ctx, id, DeployDeploying, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("status after the end: %v", err)
	}
	if r, err := s.LatestReview(ctx, pid, commit); err != nil || r.ID != id {
		t.Fatalf("latest review: %+v %v", r, err)
	}
	if u, err := s.ProjectDeploymentUsage(ctx, pid); err != nil || len(u) != 1 || u[0].Input != 100 {
		t.Fatalf("usage: %+v %v", u, err)
	}
	if u, err := s.UsageSince(ctx, time.Now().Add(-time.Hour)); err != nil || len(u) != 1 || u[0].Model != "claude-fable-5-2" {
		t.Fatalf("usage since: %+v %v", u, err)
	}

	id2, err := s.CreateDeployment(ctx, Deployment{ProjectID: pid, Commit: commit, Branch: "prod", Trigger: TriggerOverride})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.RecordDeploymentReview(ctx, id2, ReviewPassed, "", nil, ModelUsage{})
	_ = s.SetDeploymentStatus(ctx, id2, DeployDeploying, "203.0.113.9")
	if err := s.FinishDeployment(ctx, id2, DeploySucceeded, "", "ok"); err != nil {
		t.Fatal(err)
	}
	if d, err := s.LastDeployed(ctx, pid, EnvProd); err != nil || d.ID != id2 || d.Host != "203.0.113.9" {
		t.Fatalf("last deployed: %+v %v", d, err)
	}
	if d, err := s.LatestReview(ctx, pid, commit); err != nil || d.ID != id2 {
		t.Fatalf("latest review: %+v %v", d, err)
	}

	id3, _ := s.CreateDeployment(ctx, Deployment{ProjectID: pid, Commit: commit, Branch: "prod", Trigger: TriggerManual})
	if err := s.CancelDeployment(ctx, id3); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelDeployment(ctx, id3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second cancel: %v", err)
	}
	if err := s.FinishDeployment(ctx, id3, DeploySucceeded, "", "late log"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finish after cancel: %v", err)
	}
	if d, _ := s.GetDeployment(ctx, id3); d.Status != DeployCanceled || d.Log != "late log" {
		t.Fatalf("canceled: %+v", d)
	}
	id4, _ := s.CreateDeployment(ctx, Deployment{ProjectID: pid, Commit: commit, Branch: "prod", Trigger: TriggerManual})
	_ = s.SetDeploymentStatus(ctx, id4, DeployDeploying, "")
	if n, err := s.FailActiveDeployments(ctx, "interrupted"); err != nil || n != 1 {
		t.Fatalf("fail active: %d %v", n, err)
	}
	if d, _ := s.GetDeployment(ctx, id4); d.Status != DeployFailed || d.Error != "interrupted" {
		t.Fatalf("interrupted: %+v", d)
	}
	list, err := s.ListDeployments(ctx, pid, 10)
	if err != nil || len(list) != 4 || list[0].ID != id4 || list[2].Log != "" {
		t.Fatalf("list: %d %v", len(list), err)
	}
}

// TestDeployKinds checks issue #123's storage: a project that never saved
// settings starts as a static site in a container, a row from before the
// types (or any row made without a type) is custom, and the type and app
// port round-trip.
func TestDeployKinds(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, _ := s.CreateProject(ctx, Project{Name: "Site", DefaultBranch: "main"})
	c, _ := s.GetDeployConfig(ctx, id)
	if c.Kind != DeployStaticDocker || c.AppPort != 8080 {
		t.Fatalf("defaults: %+v", c)
	}
	if err := s.SetDeployKey(ctx, id, "priv", "pub"); err != nil { // creates the row with the column defaults
		t.Fatal(err)
	}
	if c, _ = s.GetDeployConfig(ctx, id); c.Kind != DeployCustom {
		t.Fatalf("existing row kind = %q", c.Kind)
	}
	c.Kind, c.AppPort = DeployContainer, 3000
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.GetDeployConfig(ctx, id); c.Kind != DeployContainer || c.AppPort != 3000 {
		t.Fatalf("saved: %+v", c)
	}
	c.Kind, c.AppPort = "", 0
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	if c, _ = s.GetDeployConfig(ctx, id); c.Kind != DeployCustom || c.AppPort != 8080 {
		t.Fatalf("empty values: %+v", c)
	}
}

// TestDeployNodes covers node targets (issue #126): a node's role must match
// its environment, Docker must be on, and two projects on one node may not
// share an app directory or public port; NodeApps lists a node's projects.
func TestDeployNodes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	approve := func(name, role string, docker bool) int64 {
		n, _ := s.CreateNode(ctx, NodeSettings{Name: name, Role: role, Docker: docker}, "tok-"+name)
		_, _ = s.EnrollNode(ctx, Enrollment{Token: "tok-" + name, PublicKey: "K" + name, Hostname: name, Arch: "amd64"})
		_ = s.ApproveNode(ctx, n.ID, "K"+name)
		return n.ID
	}
	prod, dev, nodock := approve("prod-1", NodeProd, true), approve("dev-1", NodeDev, true), approve("plain", NodeProd, false)
	shop, _ := s.CreateProject(ctx, Project{Name: "Shop Front!", DefaultBranch: "main"})
	blog, _ := s.CreateProject(ctx, Project{Name: "Blog", DefaultBranch: "main"})
	if got := AppDirName("", "Shop Front!"); got != "shop-front" {
		t.Fatalf("app dir %q", got)
	}
	if got := AppDirName("/opt/shop", "Shop"); got != "shop" {
		t.Fatalf("legacy path dir %q", got)
	}
	cfg, _ := s.GetDeployConfig(ctx, shop)
	if cfg.Target != TargetNode {
		t.Fatalf("new projects target %q", cfg.Target)
	}
	save := func(c DeployConfig) string {
		err := s.SaveDeployConfig(ctx, c)
		var ae *NodeAssignError
		if errors.As(err, &ae) {
			return ae.Field
		}
		if err != nil {
			t.Fatal(err)
		}
		return ""
	}
	cfg.ProdNodeID = dev
	if f := save(cfg); f != "prod_node" {
		t.Fatalf("a dev node as prod: %q", f)
	}
	cfg.ProdNodeID = nodock
	if f := save(cfg); f != "prod_node" {
		t.Fatalf("a node without Docker: %q", f)
	}
	cfg.ProdNodeID, cfg.DevNodeID = prod, dev
	if f := save(cfg); f != "" {
		t.Fatalf("valid: %q", f)
	}
	got, _ := s.GetDeployConfig(ctx, shop)
	if got.ProdNodeID != prod || got.DevNodeID != dev || got.NodeFor(EnvDev) != dev {
		t.Fatalf("saved %+v", got)
	}
	b, _ := s.GetDeployConfig(ctx, blog)
	b.ProdNodeID, b.DeployDir = prod, "shop-front"
	if f := save(b); f != "deploy_dir" {
		t.Fatalf("dir clash: %q", f)
	}
	b.DeployDir, b.StaticPort = "blog", 80
	if f := save(b); f != "static_port" {
		t.Fatalf("port clash: %q", f)
	}
	b.StaticPort = 8081
	if f := save(b); f != "" {
		t.Fatalf("no clash: %q", f)
	}
	apps, _ := s.NodeApps(ctx, prod)
	if len(apps) != 2 || apps[0].ProjectName != "Blog" || apps[1].Env != EnvProd {
		t.Fatalf("apps %+v", apps)
	}
	if apps, _ := s.NodeApps(ctx, dev); len(apps) != 1 || apps[0].Env != EnvDev {
		t.Fatalf("dev apps %+v", apps)
	}
	// A dev-only project is listed on its node (no prod node: NULL).
	dv, _ := s.CreateProject(ctx, Project{Name: "Dev Only", DefaultBranch: "main"})
	// The prompt note (issue #126): only for projects on nodes.
	if note := s.DeploymentNote(ctx, dv); note != "" {
		t.Fatalf("note before any node: %q", note)
	}
	dc, _ := s.GetDeployConfig(ctx, dv)
	dc.DevNodeID, dc.StaticPort, dc.DevHealthURL = dev, 9000, "http://dev.example/healthz?token=s3cret"
	if f := save(dc); f != "" {
		t.Fatalf("dev only: %q", f)
	}
	if apps, err := s.NodeApps(ctx, dev); err != nil || len(apps) != 2 {
		t.Fatalf("dev node apps with a dev-only project: %+v %v", apps, err)
	}
	if c, _ := s.GetDeployConfig(ctx, dv); c.HealthFor(EnvDev) != "http://dev.example/healthz?token=s3cret" || c.HealthFor(EnvProd) != "" {
		t.Fatalf("health per environment: %+v", c)
	}
	note := s.DeploymentNote(ctx, dv)
	if strings.Contains(note, "s3cret") {
		t.Fatalf("the note holds the URL's query: %s", note)
	}
	for _, want := range []string{"Deployments are off for this Copperforge instance", "static site", "public port 9000", "~coppersmith/apps/dev-only",
		"Prod: no prod node picked yet.", "Dev: branch main on node", "health check http://dev.example/healthz"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}
	// Dev deploys waiting; deleting a node unassigns it.
	_ = s.SetDevWanted(ctx, shop, true, true, true)
	if c, _ := s.GetDeployConfig(ctx, shop); !c.DevWanted || !c.DevReview || !c.DevAgent {
		t.Fatal("dev wanted")
	}
	_ = s.DeleteNode(ctx, dev)
	if c, _ := s.GetDeployConfig(ctx, shop); c.DevNodeID != 0 {
		t.Fatal("deleted node still assigned")
	}
	// Deployments record their node and environment.
	id, _ := s.CreateDeployment(ctx, Deployment{ProjectID: shop, Commit: "abc", Branch: "main", Trigger: TriggerDev, Env: EnvDev, NodeID: prod})
	if d, _ := s.GetDeployment(ctx, id); d.Env != EnvDev || d.NodeID != prod {
		t.Fatalf("deployment %+v", d)
	}
	// An active deployment holds agent updates of its node back (issue #131).
	if busy, err := s.NodeDeploying(ctx, prod); err != nil || !busy {
		t.Fatalf("queued deployment: busy=%v err=%v", busy, err)
	}
	if busy, _ := s.NodeDeploying(ctx, nodock); busy {
		t.Fatal("another node is busy")
	}
	_ = s.SetDeploymentStatus(ctx, id, DeployVerifying, "")
	if busy, _ := s.NodeDeploying(ctx, prod); !busy {
		t.Fatal("verifying deployment not busy")
	}
	_ = s.FinishDeployment(ctx, id, DeploySucceeded, "", "")
	if busy, _ := s.NodeDeploying(ctx, prod); busy {
		t.Fatal("ended deployment still busy")
	}
}

// TestDeployDevPort covers issue #125: the dev node can use its own public
// port, which NodeApps reports and CheckDeployNodes checks on that node.
func TestDeployDevPort(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	approve := func(name, role string) int64 {
		n, _ := s.CreateNode(ctx, NodeSettings{Name: name, Role: role, Docker: true}, "tok-"+name)
		_, _ = s.EnrollNode(ctx, Enrollment{Token: "tok-" + name, PublicKey: "K" + name, Hostname: name, Arch: "amd64"})
		_ = s.ApproveNode(ctx, n.ID, "K"+name)
		return n.ID
	}
	prod, dev := approve("prod-1", NodeProd), approve("dev-1", NodeDev)
	shop, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	blog, _ := s.CreateProject(ctx, Project{Name: "Blog", DefaultBranch: "main"})
	c, _ := s.GetDeployConfig(ctx, shop)
	c.ProdNodeID, c.DevNodeID, c.StaticPort, c.DevPort = prod, dev, 80, 8080
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetDeployConfig(ctx, shop)
	if got.DevPort != 8080 || got.PortFor(EnvDev) != 8080 || got.PortFor(EnvProd) != 80 || got.PortFor("") != 80 {
		t.Fatalf("ports %+v", got)
	}
	if apps, _ := s.NodeApps(ctx, dev); len(apps) != 1 || apps[0].StaticPort != 8080 {
		t.Fatalf("dev node apps %+v", apps)
	}
	if apps, _ := s.NodeApps(ctx, prod); len(apps) != 1 || apps[0].StaticPort != 80 {
		t.Fatalf("prod node apps %+v", apps)
	}
	// Port 80 is free on the dev node, 8080 is not.
	b, _ := s.GetDeployConfig(ctx, blog)
	b.DevNodeID, b.StaticPort = dev, 80
	if err := s.SaveDeployConfig(ctx, b); err != nil {
		t.Fatalf("free port on the dev node: %v", err)
	}
	b.DevPort = 8080
	var ae *NodeAssignError
	if err := s.SaveDeployConfig(ctx, b); !errors.As(err, &ae) || ae.Field != "dev_port" {
		t.Fatalf("dev port clash: %v", err)
	}
	// A dev port equal to the public port is stored as "the same".
	c.StaticPort, c.DevPort = 9000, 9000
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetDeployConfig(ctx, shop); got.DevPort != 0 {
		t.Fatalf("dev port %d", got.DevPort)
	}
}
