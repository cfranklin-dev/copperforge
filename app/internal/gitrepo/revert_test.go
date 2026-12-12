package gitrepo

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestRevertCommit checks issue #100: a revert undoes one commit of the
// local default branch with a new commit (merge commits relative to their
// first parent), refuses a commit changed again since (conflict, nothing
// written), commits not on the branch, the root commit and a second revert,
// and the branch list shows the first-parent history.
func TestRevertCommit(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	base := start.Commit
	branchOn(t, m, p, "agentflow/run-1", base, Change{Path: "a.txt", Content: []byte("a\n")})
	branchOn(t, m, p, "agentflow/run-2", base, Change{Path: "b.txt", Content: []byte("b\n")})
	r1, err := m.MergeBranch(ctx, p, "agentflow/run-1", "merge 1") // fast-forward
	if err != nil {
		t.Fatal(err)
	}
	r2, err := m.MergeBranch(ctx, p, "agentflow/run-2", "merge 2") // merge commit
	if err != nil {
		t.Fatal(err)
	}

	bl, err := m.Branches(p)
	if err != nil || len(bl.Recent) != 3 || bl.Recent[0].Hash != r2.Commit || !bl.Recent[0].Merge || bl.Recent[1].Hash != r1.Commit || !bl.Recent[2].Root {
		t.Fatalf("recent: %+v %v", bl.Recent, err)
	}

	// Reverting the merge commit removes b.txt and keeps a.txt.
	res, err := m.RevertCommit(ctx, p, r2.Commit)
	if err != nil || !res.Changed {
		t.Fatalf("revert merge: %+v %v", res, err)
	}
	head := commitOf(t, m.Path(1), "refs/heads/main")
	if head.Hash.String() != res.Commit || len(head.ParentHashes) != 1 || head.ParentHashes[0].String() != r2.Commit ||
		hasFile(head, "b.txt") || !hasFile(head, "a.txt") || !strings.Contains(head.Message, "This reverts commit "+r2.Commit) ||
		!strings.HasPrefix(head.Message, `Revert "merge 2"`) {
		t.Fatalf("revert commit: %+v", head)
	}
	if _, err := m.RevertCommit(ctx, p, r2.Commit); !errors.Is(err, ErrNothingToRevert) {
		t.Fatalf("second revert: %v", err)
	}

	// a.txt changed again since run-1: reverting run-1 conflicts.
	branchOn(t, m, p, "agentflow/run-3", res.Commit, Change{Path: "a.txt", Content: []byte("a2\n")})
	r3, err := m.MergeBranch(ctx, p, "agentflow/run-3", "")
	if err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := m.RevertCommit(ctx, p, r1.Commit); !errors.As(err, &conflict) || conflict.Paths[0] != "a.txt" {
		t.Fatalf("conflicting revert: %v", err)
	}
	if commitOf(t, m.Path(1), "refs/heads/main").Hash.String() != r3.Commit {
		t.Fatal("a refused revert moved main")
	}

	// Reverting the latest change restores a.txt.
	if _, err := m.RevertCommit(ctx, p, r3.Commit); err != nil {
		t.Fatal(err)
	}
	if readAt(t, m, p, "main", "a.txt") != "a\n" {
		t.Fatal("revert did not restore a.txt")
	}

	// Refused: the root commit, a commit only on another branch, bad IDs.
	if _, err := m.RevertCommit(ctx, p, base); !errors.Is(err, ErrRootCommit) {
		t.Fatalf("root: %v", err)
	}
	other := branchOn(t, m, p, "agentflow/run-4", base, Change{Path: "c.txt", Content: []byte("c\n")})
	if _, err := m.RevertCommit(ctx, p, other); !errors.Is(err, ErrNotOnBranch) {
		t.Fatalf("other branch: %v", err)
	}
	for _, bad := range []string{"", "abc", strings.Repeat("z", 40), strings.Repeat("0", 40)} {
		if _, err := m.RevertCommit(ctx, p, bad); err == nil {
			t.Errorf("revert %q succeeded", bad)
		}
	}
}
