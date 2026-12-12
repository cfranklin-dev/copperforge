package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// TestNodeShells covers recorded shell sessions (issue #126 phase 3):
// the transcript's tail is kept, sessions are pruned to the last 50 per
// node, a restart closes open ones, and they go with the node.
func TestNodeShells(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	n, _ := s.CreateNode(ctx, NodeSettings{Name: "web-1", Role: NodeDev}, "tok")
	id, err := s.OpenNodeShell(ctx, n.ID, "Administrator")
	if err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), MaxShellTranscript+10)
	big[len(big)-1] = 'Z'
	if err := s.CloseNodeShell(ctx, id, "closed by the user", big, int64(len(big))); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetNodeShell(ctx, n.ID, id)
	if err != nil || len(got.Transcript) != MaxShellTranscript || !got.Truncated || got.Bytes != int64(len(big)) || got.ClosedAt == nil ||
		got.Transcript[len(got.Transcript)-1] != big[len(big)-1] {
		t.Fatalf("closed: %v %d %v", err, len(got.Transcript), got.Truncated)
	}
	if _, err := s.GetNodeShell(ctx, n.ID+1, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another node's session: %v", err)
	}
	// A session that printed nothing closes too.
	empty, _ := s.OpenNodeShell(ctx, n.ID, "a")
	if err := s.CloseNodeShell(ctx, empty, "idle", nil, 0); err != nil {
		t.Fatalf("closing a session without output: %v", err)
	}
	if got, _ := s.GetNodeShell(ctx, n.ID, empty); got.ClosedAt == nil {
		t.Fatal("empty session not closed")
	}
	for i := 0; i < MaxShellsPerNode+5; i++ {
		if _, err := s.OpenNodeShell(ctx, n.ID, "a"); err != nil {
			t.Fatal(err)
		}
	}
	list, _ := s.ListNodeShells(ctx, n.ID)
	if len(list) != MaxShellsPerNode || list[0].ID < list[1].ID || len(list[0].Transcript) != 0 {
		t.Fatalf("list: %d", len(list))
	}
	if c, err := s.CloseOpenNodeShells(ctx, "restarted"); err != nil || c != MaxShellsPerNode {
		t.Fatalf("close open: %d %v", c, err)
	}
	_ = s.DeleteNode(ctx, n.ID)
	if list, _ := s.ListNodeShells(ctx, n.ID); len(list) != 0 {
		t.Fatal("sessions kept after the node was deleted")
	}
}
