package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestNodeEnrollment covers a node's lifecycle (issue #126): an invited
// node with a hashed single-use join token, enrollment that consumes it,
// approval of pending nodes only, an expired token, reset, and delete.
func TestNodeEnrollment(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	n, err := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeProd, Docker: true, Firewall: true, AutoUpgrades: true}, "tok-1")
	if err != nil {
		t.Fatal(err)
	}
	if n.Status != NodeInvited || !n.JoinValid(s.now()) || n.Role != NodeProd || !n.Docker {
		t.Fatalf("created: %+v", n)
	}
	var stored string
	if err := s.db.R.QueryRowContext(ctx, `SELECT join_token_hash FROM nodes WHERE id = ?`, n.ID).Scan(&stored); err != nil || stored == "tok-1" || stored == "" {
		t.Fatalf("token stored as %q (%v), want its hash", stored, err)
	}
	if _, err := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeDev, Docker: false, Firewall: true, AutoUpgrades: true}, "tok-x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	if got, err := s.NodeByJoinToken(ctx, "tok-1"); err != nil || got.ID != n.ID {
		t.Fatalf("by token: %+v %v", got, err)
	}
	if _, err := s.NodeByJoinToken(ctx, "nope"); !errors.Is(err, ErrJoinToken) {
		t.Fatalf("unknown token: %v", err)
	}
	if err := s.ApproveNode(ctx, n.ID, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("approving an invited node: %v", err)
	}

	e := Enrollment{Token: "tok-1", PublicKey: "KEY1", Hostname: "web-1", IP: "203.0.113.5", OSID: "debian", OSVersion: "12", Arch: "amd64"}
	got, err := s.EnrollNode(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != NodePending || got.PublicKey != "KEY1" || got.EnrollIP != "203.0.113.5" || got.JoinExpiresAt != nil {
		t.Fatalf("enrolled: %+v", got)
	}
	if _, err := s.EnrollNode(ctx, e); !errors.Is(err, ErrJoinToken) {
		t.Fatalf("token reused: %v", err)
	}
	if err := s.ApproveNode(ctx, n.ID, "OTHERKEY"); !errors.Is(err, ErrNodeKeyChanged) {
		t.Fatalf("approving another key: %v", err)
	}
	if err := s.ApproveNode(ctx, n.ID, "KEY1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetNodeJoin(ctx, n.ID, "tok-x"); !errors.Is(err, ErrNodeActive) {
		t.Fatalf("re-enrolling an approved node: %v", err)
	}
	if got, _ := s.GetNode(ctx, n.ID); got.Status != NodeActive || got.ApprovedAt == nil {
		t.Fatalf("approved: %+v", got)
	}
	if err := s.NodeSeen(ctx, n.ID, "v1", map[string]int{"cpus": 2}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetNode(ctx, n.ID); got.AgentVersion != "v1" || got.Facts != `{"cpus":2}` || got.LastSeenAt == nil {
		t.Fatalf("seen: %+v", got)
	}

	// An expired token is refused; a reset issues a new one and forgets the key.
	m, _ := s.CreateNode(ctx, NodeSettings{Name: "db-1", Role: NodeDev, Docker: false, Firewall: true, AutoUpgrades: true}, "tok-2")
	s.now = func() time.Time { return time.Now().UTC().Add(2 * JoinTokenTTL) }
	if _, err := s.EnrollNode(ctx, Enrollment{Token: "tok-2", PublicKey: "KEY2", Hostname: "db-1", Arch: "arm64"}); !errors.Is(err, ErrJoinToken) {
		t.Fatalf("expired token: %v", err)
	}
	if err := s.ResetNodeJoin(ctx, m.ID, "tok-3"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetNode(ctx, m.ID); got.Status != NodeInvited || got.PublicKey != "" || !got.JoinValid(s.now()) {
		t.Fatalf("reset: %+v", got)
	}
	if err := s.DeleteNode(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetNode(ctx, m.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted node: %v", err)
	}
}

// TestNodeSetupLifecycle covers phase 2: approval and settings mark a node
// for setup, one setup runs at a time, a disconnect retries it, and a
// restart fails running setups so they run again.
func TestNodeSetupLifecycle(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	n, _ := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeProd, Docker: true, Firewall: true, AutoUpgrades: true}, "tok")
	if _, ok, _ := s.ClaimNodeSetup(ctx, n.ID); ok {
		t.Fatal("an invited node was set up")
	}
	if err := s.RequestNodeSetup(ctx, n.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setup of an unapproved node: %v", err)
	}
	_, _ = s.EnrollNode(ctx, Enrollment{Token: "tok", PublicKey: "K", Hostname: "h", Arch: "amd64"})
	if err := s.ApproveNode(ctx, n.ID, "K"); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.ClaimNodeSetup(ctx, n.ID)
	if err != nil || !ok || got.SetupStatus != NodeSetupRunning || got.SetupWanted || !got.Firewall || !got.AutoUpgrades {
		t.Fatalf("claim after approval: %+v %v %v", got, ok, err)
	}
	// Settings saved while it runs: wanted again, but not claimable yet.
	if err := s.UpdateNodeSettings(ctx, n.ID, NodeSettings{Name: "web-2", Role: NodeDev, Docker: false, Firewall: true, ExtraPorts: "8080", AutoUpgrades: false}); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.ClaimNodeSetup(ctx, n.ID); ok {
		t.Fatal("a second setup started while one runs")
	}
	if err := s.SetNodeSetupProgress(ctx, n.ID, `{"user":{"state":"ok"}}`, "line\n"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishNodeSetup(ctx, n.ID, NodeSetupSucceeded, `{"user":{"state":"ok"}}`, strings.Repeat("x", MaxNodeSetupLog+10), "", false); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetNode(ctx, n.ID)
	if got.SetupStatus != NodeSetupSucceeded || len(got.SetupLog) != MaxNodeSetupLog || !got.SetupWanted || got.Name != "web-2" || got.ExtraPorts != "8080" || got.Docker {
		t.Fatalf("after finish: status=%s log=%d wanted=%v %+v", got.SetupStatus, len(got.SetupLog), got.SetupWanted, got)
	}
	// The settings saved meanwhile start the next setup; a disconnect retries it.
	if _, ok, _ := s.ClaimNodeSetup(ctx, n.ID); !ok {
		t.Fatal("wanted setup not claimable")
	}
	_ = s.FinishNodeSetup(ctx, n.ID, NodeSetupFailed, "{}", "", "the agent disconnected", true)
	if got, _ := s.GetNode(ctx, n.ID); !got.SetupWanted || got.SetupError != "the agent disconnected" {
		t.Fatalf("retry: %+v", got)
	}
	_, _, _ = s.ClaimNodeSetup(ctx, n.ID)
	if c, err := s.FailRunningNodeSetups(ctx, "restarted"); err != nil || c != 1 {
		t.Fatalf("fail running: %d %v", c, err)
	}
	if got, _ := s.GetNode(ctx, n.ID); got.SetupStatus != NodeSetupFailed || !got.SetupWanted {
		t.Fatalf("after restart: %+v", got)
	}
	if err := s.UpdateNodeSettings(ctx, n.ID, NodeSettings{Name: "web-2", Role: NodeDev}); err != nil {
		t.Fatal(err)
	}
	other, _ := s.CreateNode(ctx, NodeSettings{Name: "db-1", Role: NodeDev, Docker: false, Firewall: true, AutoUpgrades: true}, "tok2")
	if err := s.UpdateNodeSettings(ctx, other.ID, NodeSettings{Name: "web-2", Role: NodeDev}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
}
