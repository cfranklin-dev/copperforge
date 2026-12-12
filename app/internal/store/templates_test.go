package store

import (
	"context"
	"errors"
	"testing"

	"copperforge/internal/compose"
)

// TestContainerTemplates covers issue #143's storage: the old Docker types
// migrate to the template with their ports and database, a saved template
// moves the deployment settings to it (primary port, extra ports by
// environment, database), invalid templates and port clashes are refused
// unsaved, and the compile outcome is recorded.
func TestContainerTemplates(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if _, err := s.GetContainerTemplate(ctx, pid); !errors.Is(err, ErrNotFound) || s.HasContainerTemplate(ctx, pid) {
		t.Fatalf("no template: %v", err)
	}
	cfg, _ := s.GetDeployConfig(ctx, pid)
	cfg.Kind, cfg.AppPort, cfg.StaticPort, cfg.DevPort, cfg.Database, cfg.DBMajor = DeployContainer, 3000, 8081, 8082, true, 18
	if err := s.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if ids, _ := s.LegacyTemplateProjects(ctx); len(ids) != 1 || ids[0] != pid {
		t.Fatalf("legacy projects %v", ids)
	}
	if ok, err := s.MigrateLegacyTemplate(ctx, pid); !ok || err != nil {
		t.Fatalf("migrate: %v %v", ok, err)
	}
	if ok, _ := s.MigrateLegacyTemplate(ctx, pid); ok {
		t.Fatal("migrated twice")
	}
	tmpl, err := s.GetContainerTemplate(ctx, pid)
	if err != nil || tmpl.Spec.Postgres != 18 || len(tmpl.Spec.Services) != 1 || !tmpl.Spec.Services[0].Database {
		t.Fatalf("migrated template: %+v %v", tmpl, err)
	}
	c, _ := s.GetDeployConfig(ctx, pid)
	if c.Kind != DeployCompose || c.StaticPort != 8081 || c.DevPort != 8082 || c.AppPort != 3000 || !c.DatabaseOn() || c.DBMajor != 18 {
		t.Fatalf("migrated config: %+v", c)
	}
	if ids, _ := s.LegacyTemplateProjects(ctx); len(ids) != 0 {
		t.Fatalf("still legacy: %v", ids)
	}

	// A second public UDP port: an extra port per environment.
	spec := tmpl.Spec
	spec.Services[0].Ports = append(spec.Services[0].Ports, compose.Port{Container: 9000, Protocol: "udp", Public: true, Prod: 9000, Dev: 9001})
	if _, err := s.SaveContainerTemplate(ctx, pid, spec); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetDeployConfig(ctx, pid)
	if len(c.ExtraProd) != 1 || c.ExtraProd[0].String() != "9000/udp" || len(c.ExtraDev) != 1 || c.ExtraDev[0].String() != "9001/udp" {
		t.Fatalf("extra ports: %+v %+v", c.ExtraProd, c.ExtraDev)
	}
	if ps := c.PortsFor(EnvDev); len(ps) != 2 || ps[0].String() != "8082/tcp" || ps[1].String() != "9001/udp" {
		t.Fatalf("dev ports: %v", ps)
	}

	// Invalid: refused, nothing saved.
	bad := spec
	bad.Services = append([]compose.Service(nil), spec.Services...)
	bad.Services[0].Name = "Bad Name"
	if _, err := s.SaveContainerTemplate(ctx, pid, bad); !errors.Is(err, compose.ErrInvalid) {
		t.Fatalf("invalid: %v", err)
	}
	if cur, _ := s.GetContainerTemplate(ctx, pid); cur.Spec.Services[0].Name != spec.Services[0].Name {
		t.Fatal("an invalid template was saved")
	}

	// Another project may not take a port on the same node.
	node, _ := s.CreateNode(ctx, NodeSettings{Name: "prod-1", Role: NodeProd, Docker: true}, "tok-1")
	_, _ = s.EnrollNode(ctx, Enrollment{Token: "tok-1", PublicKey: "K1", Hostname: "prod-1", Arch: "amd64"})
	_ = s.ApproveNode(ctx, node.ID, "K1")
	c.ProdNodeID = node.ID
	if err := s.SaveDeployConfig(ctx, c); err != nil {
		t.Fatal(err)
	}
	other, _ := s.CreateProject(ctx, Project{Name: "Blog", DefaultBranch: "main"})
	oc, _ := s.GetDeployConfig(ctx, other)
	oc.ProdNodeID = node.ID
	oc.StaticPort = 8090
	if err := s.SaveDeployConfig(ctx, oc); err != nil {
		t.Fatal(err)
	}
	var ae *NodeAssignError
	if _, err := s.SaveContainerTemplate(ctx, other, compose.FromLegacy(DeployStaticDocker, 0, 9000, 0, false, 0)); err != nil {
		t.Fatalf("tcp 9000 next to udp 9000: %v", err)
	}
	clash := compose.FromLegacy(DeployStaticDocker, 0, 8081, 0, false, 0)
	if _, err := s.SaveContainerTemplate(ctx, other, clash); !errors.As(err, &ae) {
		t.Fatalf("port clash: %v", err)
	}

	if err := s.SetTemplateCompiled(ctx, pid, "abc123", ""); err != nil {
		t.Fatal(err)
	}
	if cur, _ := s.GetContainerTemplate(ctx, pid); cur.CompiledCommit != "abc123" || cur.CompileError != "" {
		t.Fatalf("compiled: %+v", cur)
	}
}

// TestTemplateProposals covers proposals: valid templates only, pending
// first, decided once with the actor, and the cap on pending ones.
func TestTemplateProposals(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	spec := compose.FromLegacy(DeployContainer, 3000, 80, 0, false, 0)
	if _, err := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, Source: ProposalFromRun, Spec: compose.Template{}}); !errors.Is(err, compose.ErrInvalid) {
		t.Fatalf("empty template: %v", err)
	}
	first, err := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, Source: ProposalFromAutofill, Summary: "  first  ", Spec: spec})
	if err != nil {
		t.Fatal(err)
	}
	second, _ := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, Source: ProposalFromRun, Spec: spec})
	if err := s.DecideTemplateProposal(WithActor(ctx, Actor{Name: "admin"}), pid, first, ProposalRejected); err != nil {
		t.Fatal(err)
	}
	if err := s.DecideTemplateProposal(ctx, pid, first, ProposalAccepted); !errors.Is(err, ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	if err := s.DecideTemplateProposal(ctx, pid, 999, ProposalAccepted); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	ps, _ := s.ListTemplateProposals(ctx, pid, 10)
	if len(ps) != 2 || ps[0].ID != second || ps[0].Status != ProposalPending || ps[1].Status != ProposalRejected || ps[1].DecidedBy != "admin" ||
		ps[1].Summary != "first" || ps[1].DecidedAt == nil || ps[1].Spec.JSON() != spec.JSON() {
		t.Fatalf("list: %+v", ps)
	}
	for i := 1; i < MaxPendingProposals; i++ {
		if _, err := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, Source: ProposalFromRun, Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateTemplateProposal(ctx, TemplateProposal{ProjectID: pid, Source: ProposalFromRun, Spec: spec}); !errors.Is(err, ErrTooManyProposals) {
		t.Fatalf("cap: %v", err)
	}
}
