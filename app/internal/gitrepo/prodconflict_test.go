package gitrepo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
)

// prodConflictSetup gives a local project whose prod has a hotfix and
// changes to a.txt and b.txt that conflict with dev's (issue #166).
func prodConflictSetup(t *testing.T) (*Manager, Project) {
	t.Helper()
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	base := branchOn(t, m, p, "agentflow/run-1", start.Commit,
		Change{Path: "a.txt", Content: []byte("one\ntwo\nthree\n")}, Change{Path: "b.txt", Content: []byte("b\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(ctx, p, "prod", false); err != nil {
		t.Fatal(err)
	}
	hot := branchOn(t, m, p, "agentflow/run-2", base,
		Change{Path: "a.txt", Content: []byte("one\nPROD\nthree\n")}, Change{Path: "b.txt", Content: []byte("prod b\n")},
		Change{Path: "hotfix.txt", Content: []byte("fix\n")})
	setRef(t, m, p, "refs/heads/prod", hot)
	branchOn(t, m, p, "agentflow/run-3", base,
		Change{Path: "a.txt", Content: []byte("one\nDEV\nthree\n")}, Change{Path: "b.txt", Content: []byte("dev b\n")},
		Change{Path: "new.txt", Content: []byte("new\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-3", ""); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := m.Promote(ctx, p, "prod", false); !errors.As(err, &conflict) {
		t.Fatalf("promote should conflict: %v", err)
	}
	return m, p
}

// adoptAndPromote merges a resolution into dev the way the web handler
// does and checks that promoting is then a plain fast-forward.
func adoptAndPromote(t *testing.T, m *Manager, p Project, res Resolution) {
	t.Helper()
	ctx := context.Background()
	if err := m.AdoptResolution(p, "agentflow/resolved-prod", res.Commit); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/resolved-prod", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ProdConflicts(p, "prod"); !errors.Is(err, ErrNoConflict) {
		t.Fatalf("conflicts after resolving: %v", err)
	}
	pr, err := m.Promote(ctx, p, "prod", false)
	if err != nil || !pr.FastForward {
		t.Fatalf("promote after resolving: %+v %v", pr, err)
	}
}

// TestProdConflictResolvedByHand covers the hand resolution: the report
// lists both files with an editable merge, a stale view, a missing pick
// and leftover markers are refused, and a valid choice lands on dev so
// Promote fast-forwards.
func TestProdConflictResolvedByHand(t *testing.T) {
	ctx := context.Background()
	m, p := prodConflictSetup(t)
	rep, err := m.ProdConflicts(p, "prod")
	if err != nil || len(rep.Files) != 2 || rep.Files[0].Path != "a.txt" || rep.Files[1].Path != "b.txt" {
		t.Fatalf("report: %+v %v", rep, err)
	}
	a := rep.Files[0]
	if !a.Editable || !strings.Contains(a.Merged, "<<<<<<< main") || !strings.Contains(a.Merged, ">>>>>>> prod") {
		t.Fatalf("merged text: %+v", a)
	}
	dev, prod := rep.TargetCommit, rep.BranchCommit

	ok := map[string]Pick{"a.txt": {Side: PickEdit, Text: "one\r\nBOTH\r\nthree\r\n"}, "b.txt": {Side: PickProd}}
	if _, err := m.ResolveProdByHand(ctx, p, "prod", prod, dev, ok); !errors.Is(err, ErrTipsMoved) {
		t.Fatalf("swapped tips: %v", err)
	}
	if _, err := m.ResolveProdByHand(ctx, p, "prod", dev, prod, map[string]Pick{"a.txt": {Side: PickDev}}); !errors.Is(err, ErrTipsMoved) {
		t.Fatalf("missing pick: %v", err)
	}
	var marker *MarkerError
	if _, err := m.ResolveProdByHand(ctx, p, "prod", dev, prod, map[string]Pick{"a.txt": {Side: PickEdit, Text: a.Merged}, "b.txt": {Side: PickDev}}); !errors.As(err, &marker) {
		t.Fatalf("markers: %v", err)
	}
	if readRef(t, m, p, "refs/heads/main") != dev {
		t.Fatal("a refused resolution moved dev")
	}

	res, err := m.ResolveProdByHand(ctx, p, "prod", dev, prod, ok)
	if err != nil {
		t.Fatal(err)
	}
	c := commitOfHash(t, m.Path(p.ID), plumbing.NewHash(res.Commit))
	if len(c.ParentHashes) != 2 || c.ParentHashes[0].String() != dev || c.ParentHashes[1].String() != prod ||
		!strings.Contains(c.Message, "a.txt: edited by hand") || !strings.Contains(c.Message, "b.txt: took prod") {
		t.Fatalf("resolution commit: %+v", c)
	}
	adoptAndPromote(t, m, p, res)
	for name, want := range map[string]string{"a.txt": "one\nBOTH\nthree\n", "b.txt": "prod b\n", "hotfix.txt": "fix\n", "new.txt": "new\n"} {
		if got := readAt(t, m, p, "prod", name); got != want {
			t.Errorf("prod %s = %q, want %q", name, got, want)
		}
	}
}

// TestProdConflictPreparedForResolver covers the resolver's starting
// commit: markers where both sides changed a hunk, prod's other changes
// applied, nothing referenced.
func TestProdConflictPreparedForResolver(t *testing.T) {
	ctx := context.Background()
	m, p := prodConflictSetup(t)
	dev := readRef(t, m, p, "refs/heads/main")
	res, err := m.PrepareProdResolution(ctx, p, "prod")
	if err != nil || len(res.Paths) != 2 || res.Target != "main" {
		t.Fatalf("prepare: %+v %v", res, err)
	}
	c := commitOfHash(t, m.Path(p.ID), plumbing.NewHash(res.Commit))
	if len(c.ParentHashes) != 2 || c.ParentHashes[0].String() != dev || !hasFile(c, "hotfix.txt") || !hasFile(c, "new.txt") {
		t.Fatalf("prepared commit: %+v", c)
	}
	if readRef(t, m, p, "refs/heads/main") != dev || c.ParentHashes[1].String() != readRef(t, m, p, "refs/heads/prod") {
		t.Fatal("preparing moved dev, or the second parent is not prod")
	}
	// The resolver's edits on top of the prepared commit, merged like its
	// merge step does, make the next Promote a fast-forward.
	branchOn(t, m, p, "agentflow/run-9", res.Commit,
		Change{Path: "a.txt", Content: []byte("one\nBOTH\nthree\n")}, Change{Path: "b.txt", Content: []byte("both b\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-9", ""); err != nil {
		t.Fatal(err)
	}
	if pr, err := m.Promote(ctx, p, "prod", false); err != nil || !pr.FastForward || readAt(t, m, p, "prod", "b.txt") != "both b\n" {
		t.Fatalf("promote after the resolver: %+v %v", pr, err)
	}
	// Without a conflict there is nothing to prepare.
	m2 := New(t.TempDir(), "", "")
	p2 := Project{ID: 2, Name: "Clean", DefaultBranch: "main"}
	if _, err := m2.Resolve(ctx, p2, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Promote(ctx, p2, "prod", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.PrepareProdResolution(ctx, p2, "prod"); !errors.Is(err, ErrNoConflict) {
		t.Fatalf("clean prepare: %v", err)
	}
	if _, err := m2.ProdConflicts(p2, "prod"); !errors.Is(err, ErrNoConflict) {
		t.Fatalf("clean report: %v", err)
	}
}

// TestProdConflictRemoteProdAhead covers a remote whose prod got a commit
// pushed from elsewhere that Copperforge's copy lacks: resolving fetches it
// first, so the resolution includes it and Promote then fast-forwards.
func TestProdConflictRemoteProdAhead(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 3, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	first, err := m.Promote(ctx, p, "prod", false) // local prod at origin/main, not pushed
	if err != nil {
		t.Fatal(err)
	}
	outsideCommit(t, m, remote, "prod", "x.txt", plumbing.NewHash(first.Commit))
	branchOn(t, m, p, "agentflow/run-1", first.Commit, Change{Path: "x.txt", Content: []byte("dev\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	p.AllowPush = true // dev on the remote too, as automatic sync keeps it
	if _, err := m.PushDefault(ctx, p); err != nil {
		t.Fatal(err)
	}
	p.AllowPush = false
	if readRef(t, m, p, "refs/heads/prod") != first.Commit {
		t.Fatal("local prod should still lack the outside commit")
	}
	if _, err := m.PrepareProdResolution(ctx, p, "prod"); err != nil { // fetches and syncs prod
		t.Fatalf("prepare: %v", err)
	}
	rep, err := m.ProdConflicts(p, "prod")
	if err != nil || len(rep.Files) != 1 || rep.Files[0].Path != "x.txt" {
		t.Fatalf("report: %+v %v", rep, err)
	}
	res, err := m.ResolveProdByHand(ctx, p, "prod", rep.TargetCommit, rep.BranchCommit, map[string]Pick{"x.txt": {Side: PickDev}})
	if err != nil {
		t.Fatal(err)
	}
	adoptAndPromote(t, m, p, res)
	if got := readAt(t, m, p, "prod", "x.txt"); got != "dev\n" {
		t.Fatalf("prod x.txt = %q", got)
	}
}

// TestProdConflictEditCap covers the size cap on hand editing: a large
// conflicting file offers only a whole side, so the form stays small.
func TestProdConflictEditCap(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 4, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	big := func(s string) []byte { return []byte(strings.Repeat(s+"\n", MaxEditBytes/len(s)+10)) }
	base := branchOn(t, m, p, "agentflow/run-1", start.Commit, Change{Path: "lock.txt", Content: big("base")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(ctx, p, "prod", false); err != nil {
		t.Fatal(err)
	}
	setRef(t, m, p, "refs/heads/prod", branchOn(t, m, p, "agentflow/run-2", base, Change{Path: "lock.txt", Content: big("prod")}))
	branchOn(t, m, p, "agentflow/run-3", base, Change{Path: "lock.txt", Content: big("dev!")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-3", ""); err != nil {
		t.Fatal(err)
	}
	rep, err := m.ProdConflicts(p, "prod")
	if err != nil || len(rep.Files) != 1 || rep.Files[0].Editable || rep.Files[0].Merged != "" {
		t.Fatalf("large file offered for editing: %v %v", err, len(rep.Files))
	}
	res, err := m.ResolveProdByHand(ctx, p, "prod", rep.TargetCommit, rep.BranchCommit, map[string]Pick{"lock.txt": {Side: PickProd}})
	if err != nil {
		t.Fatal(err)
	}
	adoptAndPromote(t, m, p, res)
}
