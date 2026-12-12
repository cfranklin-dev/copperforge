package gitrepo

import (
	"context"
	"testing"
)

// TestCommitDefault checks the container template's commit (issue #143):
// files land on the local default branch on top of its tip, an unchanged
// file makes no commit, and paths outside the repository are refused.
func TestCommitDefault(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	files := []Change{{Path: ".copperforge/compose.yaml", Content: []byte("name: x\n")}, {Path: ".copperforge/compose.dev.yaml", Content: []byte("services: {}\n")}}
	res, err := m.CommitDefault(ctx, p, append([]Change(nil), files...), "chore: compose")
	if err != nil || !res.Changed {
		t.Fatalf("first: %+v %v", res, err)
	}
	head := commitOf(t, m.Path(1), "refs/heads/main")
	if head.Hash.String() != res.Commit || len(head.ParentHashes) != 1 || !hasFile(head, ".copperforge/compose.yaml") || !hasFile(head, "README.md") {
		t.Fatalf("head: %+v", head)
	}
	if b, err := m.ReadFile(1, "main", ".copperforge/compose.yaml"); err != nil || string(b) != "name: x\n" {
		t.Fatalf("read back: %q %v", b, err)
	}
	again, err := m.CommitDefault(ctx, p, append([]Change(nil), files...), "chore: compose")
	if err != nil || again.Changed || again.Commit != res.Commit {
		t.Fatalf("unchanged: %+v %v", again, err)
	}
	if _, err := m.CommitDefault(ctx, p, []Change{{Path: "../x", Content: []byte("x")}}, "bad"); err == nil {
		t.Fatal("a path outside the repository was accepted")
	}
}
