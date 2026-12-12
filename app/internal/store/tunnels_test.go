package store

import (
	"context"
	"errors"
	"testing"
)

func TestTunnelsAndRoutes(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	n, err := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeProd, Docker: true}, "tok-1")
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})

	if _, err := s.GetTunnel(ctx, n.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no tunnel yet: %v", err)
	}
	tun, err := s.StartTunnel(ctx, n.ID, "copperforge-web-1-1")
	if err != nil || tun.State != TunnelInstalling {
		t.Fatalf("start: %+v %v", tun, err)
	}
	if _, err := s.StartTunnel(ctx, n.ID, "x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("second start while installing: %v", err)
	}
	if err := s.SetTunnelID(ctx, n.ID, "abc"); err != nil {
		t.Fatal(err)
	}

	app, err := s.SaveRoute(ctx, TunnelRoute{NodeID: n.ID, Hostname: "shop.example.com", ZoneID: "z", ZoneName: "example.com",
		ProjectID: pid, Env: EnvProd, Scheme: "http", TunnelOnly: true, DNSState: DNSPending})
	if err != nil || app.ProjectName != "Shop" || !app.App() {
		t.Fatalf("save app route: %+v %v", app, err)
	}
	if _, err := s.SaveRoute(ctx, TunnelRoute{NodeID: n.ID, Hostname: "shop.example.com", ZoneID: "z", ZoneName: "example.com", Scheme: "http", Port: 80}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate hostname: %v", err)
	}
	if taken, _ := s.RouteHostnameTaken(ctx, "shop.example.com", app.ID); taken {
		t.Fatal("a route's own hostname counts as taken")
	}
	// A failed tunnel closes nothing; a (re)install keeps ports closed.
	if err := s.FinishTunnel(ctx, n.ID, "", "boom"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.TunnelOnlyApps(ctx, n.ID); len(m) != 0 {
		t.Fatalf("closed while failed: %v", m)
	}
	if _, err := s.StartTunnel(ctx, n.ID, "x"); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.TunnelOnlyApps(ctx, n.ID); !m[AppKey(pid, EnvProd)] {
		t.Fatalf("reopened during a reinstall: %v", m)
	}
	if err := s.FinishTunnel(ctx, n.ID, "2026.11.2", ""); err != nil {
		t.Fatal(err)
	}
	if m, _ := s.TunnelOnlyApps(ctx, n.ID); !m[AppKey(pid, EnvProd)] {
		t.Fatalf("not closed when on: %v", m)
	}
	if err := s.SetHealthURL(ctx, pid, EnvDev, "https://dev.example.com/"); err != nil {
		t.Fatal(err)
	}

	if _, err := s.RemovingTunnel(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.FailInterruptedTunnels(ctx); err != nil {
		t.Fatal(err)
	}
	if tun, _ := s.GetTunnel(ctx, n.ID); tun.State != TunnelFailed || tun.Version != "2026.11.2" {
		t.Fatalf("interrupted removal: %+v", tun)
	}

	// Deleting the project takes its routes along.
	if err := s.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if rs, _ := s.NodeRoutes(ctx, n.ID); len(rs) != 0 {
		t.Fatalf("routes after project delete: %+v", rs)
	}
	if err := s.DeleteTunnel(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	if ts, _ := s.ListTunnels(ctx); len(ts) != 0 {
		t.Fatalf("tunnels left: %+v", ts)
	}
}
