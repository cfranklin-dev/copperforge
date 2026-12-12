package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestCommitDiff checks issue #107: a commit's diff against its first
// parent (added, modified, deleted and binary files), the first commit
// against an empty tree, a merge commit against its first parent, and
// refusals for bad and unknown commits.
func TestCommitDiff(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	base := start.Commit
	c1 := branchOn(t, m, p, "agentflow/run-1", base,
		Change{Path: "a.txt", Content: []byte("one\ntwo\n")}, Change{Path: "img.bin", Content: []byte{0, 1, 2}})
	c2 := branchOn(t, m, p, "agentflow/run-1", c1,
		Change{Path: "a.txt", Content: []byte("one\n2\n")}, Change{Path: "img.bin", Deleted: true}, Change{Path: "n.txt", Content: []byte("<b>\n")})

	d, err := m.CommitDiff(1, strings.ToUpper(c2))
	if err != nil {
		t.Fatal(err)
	}
	if d.Hash != c2 || d.Root() || d.Merge() || len(d.Parents) != 1 || d.Parents[0] != c1 || d.Subject != "change on agentflow/run-1" || len(d.Files) != 3 {
		t.Fatalf("diff: %+v", d)
	}
	a, img, n := d.Files[0], d.Files[1], d.Files[2]
	if a.Path != "a.txt" || a.New || a.Deleted || a.Adds != 1 || a.Dels != 1 {
		t.Fatalf("a.txt: %+v", a)
	}
	if img.Path != "img.bin" || !img.Deleted || !strings.Contains(img.Note, "binary") {
		t.Fatalf("img.bin: %+v", img)
	}
	if n.Path != "n.txt" || !n.New || n.Adds != 1 || n.Lines[len(n.Lines)-1].Text != "+<b>" {
		t.Fatalf("n.txt: %+v", n)
	}
	if d.Adds() != 2 || d.Dels() != 1 {
		t.Fatalf("totals %d/%d", d.Adds(), d.Dels())
	}

	// The first commit is diffed against nothing.
	root, err := m.CommitDiff(1, base)
	if err != nil || !root.Root() || len(root.Files) == 0 || !root.Files[0].New {
		t.Fatalf("root: %+v %v", root, err)
	}

	// A merge commit shows what it brought into its first parent.
	branchOn(t, m, p, "agentflow/run-2", base, Change{Path: "b.txt", Content: []byte("b\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	mr, err := m.MergeBranch(ctx, p, "agentflow/run-2", "")
	if err != nil || mr.FastForward {
		t.Fatalf("merge: %+v %v", mr, err)
	}
	md, err := m.CommitDiff(1, mr.Commit)
	if err != nil || !md.Merge() || len(md.Files) != 1 || md.Files[0].Path != "b.txt" {
		t.Fatalf("merge diff: %+v %v", md, err)
	}

	if _, err := m.CommitDiff(1, "main"); !errors.Is(err, ErrNotCommitID) {
		t.Fatalf("branch name: %v", err)
	}
	if _, err := m.CommitDiff(1, strings.Repeat("ab", 20)); !errors.Is(err, ErrCommitNotFound) {
		t.Fatalf("unknown commit: %v", err)
	}
	if _, err := m.CommitDiff(2, c2); !errors.Is(err, ErrCommitNotFound) {
		t.Fatalf("other project: %v", err)
	}
}

// TestCommitDiffLimits checks that a commit touching more files than the
// limits allow lists the rest by name or count only.
func TestCommitDiffLimits(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("line\n", MaxCommitDiffLines)
	changes := []Change{{Path: "0big.txt", Content: []byte(big)}, {Path: "1big.txt", Content: []byte(big)}}
	for i := range MaxCommitDiffFiles + 4 {
		changes = append(changes, Change{Path: fmt.Sprintf("f/%03d.txt", i), Content: []byte("x\n")})
	}
	c := branchOn(t, m, p, "agentflow/run-1", start.Commit, changes...)
	d, err := m.CommitDiff(1, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Files) != MaxCommitDiffFiles || d.Omitted != 6 || !d.Limited || !d.Files[0].Truncated || !d.Files[1].Truncated {
		t.Fatalf("limits: files %d omitted %d limited %v", len(d.Files), d.Omitted, d.Limited)
	}
	if last := d.Files[len(d.Files)-1]; last.Lines != nil || !strings.Contains(last.Note, "limit") {
		t.Fatalf("last file: %+v", last)
	}
}
