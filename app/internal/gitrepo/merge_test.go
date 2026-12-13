package gitrepo

import (
	"context"
	"errors"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// branchOn commits changes to a new branch starting at base.
func branchOn(t *testing.T, m *Manager, p Project, branch, base string, changes ...Change) string {
	t.Helper()
	res, err := m.CommitChanges(context.Background(), p, branch, base, changes, "change on "+branch)
	if err != nil {
		t.Fatal(err)
	}
	return res.Commit
}

func readAt(t *testing.T, m *Manager, p Project, ref, name string) string {
	t.Helper()
	b, err := m.ReadFile(p.ID, ref, name)
	if err != nil {
		t.Fatalf("read %s at %s: %v", name, ref, err)
	}
	return string(b)
}

func names(bl BranchList) []string {
	var out []string
	for _, b := range bl.Unmerged {
		out = append(out, b.Name)
	}
	return out
}

func TestMergeLocalProject(t *testing.T) {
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
	branchOn(t, m, p, "agentflow/run-3", base, Change{Path: "a.txt", Content: []byte("other a\n")})
	if _, err := m.Save(ctx, p, runCommit(4)); err != nil { // only run records
		t.Fatal(err)
	}

	bl, err := m.Branches(p)
	if err != nil || !bl.Exists || len(bl.Unmerged) != 4 || bl.Remote {
		t.Fatalf("branches: %+v %v", bl, err)
	}
	for _, b := range bl.Unmerged {
		if b.Ahead != 1 || b.RunID == 0 || b.RecordsOnly != (b.Name == "agentflow/run-4") {
			t.Fatalf("branch info: %+v", b)
		}
	}

	// The first merge fast-forwards.
	res, err := m.MergeBranch(ctx, p, "agentflow/run-1", "merge 1")
	if err != nil || !res.FastForward || !res.Changed {
		t.Fatalf("merge 1: %+v %v", res, err)
	}
	if readAt(t, m, p, "main", "a.txt") != "a\n" {
		t.Fatal("main lacks a.txt")
	}
	// The second needs a merge commit with both parents and both files.
	res, err = m.MergeBranch(ctx, p, "agentflow/run-2", "merge 2")
	if err != nil || res.FastForward {
		t.Fatalf("merge 2: %+v %v", res, err)
	}
	mc := commitOf(t, m.Path(1), "refs/heads/main")
	if len(mc.ParentHashes) != 2 || mc.Message != "merge 2" || !hasFile(mc, "a.txt") || !hasFile(mc, "b.txt") || !hasFile(mc, "README.md") {
		t.Fatalf("merge commit: %+v", mc)
	}
	// Merged branches leave the list.
	if bl, _ := m.Branches(p); len(bl.Unmerged) != 2 {
		t.Fatalf("after merges: %v", names(bl))
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("merge again: %v", err)
	}

	// A conflicting change is refused and main does not move.
	_, err = m.MergeBranch(ctx, p, "agentflow/run-3", "merge 3")
	var conflict *ConflictError
	if !errors.As(err, &conflict) || len(conflict.Paths) != 1 || conflict.Paths[0] != "a.txt" {
		t.Fatalf("conflict: %v", err)
	}
	if commitOf(t, m.Path(1), "refs/heads/main").Hash != mc.Hash {
		t.Fatal("a refused merge moved main")
	}

	// New run branches start from the merged main (no remote).
	if r, err := m.Resolve(ctx, p, "agentflow/run-9", ""); err != nil || r.Commit != mc.Hash.String() {
		t.Fatalf("next run base: %+v %v", r, err)
	}

	for _, bad := range []string{"main", "agentflow/../main", "agentflow/run-404"} {
		if _, err := m.MergeBranch(ctx, p, bad, ""); err == nil {
			t.Errorf("merge %q succeeded", bad)
		}
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-404", ""); !errors.Is(err, ErrBranchNotFound) {
		t.Fatalf("missing branch: %v", err)
	}
}

func TestMergeTreesSameChangeDeletesAndModes(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 2, Name: "Shop", DefaultBranch: "main"}
	start, _ := m.Resolve(ctx, p, "agentflow/run-1", "")
	setup := branchOn(t, m, p, "agentflow/setup", start.Commit,
		Change{Path: "keep.txt", Content: []byte("k")}, Change{Path: "dir/gone.txt", Content: []byte("g")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/setup", ""); err != nil {
		t.Fatal(err)
	}
	// Mark a file executable on one side by writing the tree directly.
	repo, _ := git.PlainOpen(m.Path(2))
	sc, _ := repo.CommitObject(plumbing.NewHash(setup))
	blob, _ := writeBlob(repo, []byte("#!/bin/sh\n"))
	tree, err := putEntry(repo, sc.TreeHash, []string{"run.sh"}, &object.TreeEntry{Mode: filemode.Executable, Hash: blob})
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := m.writeCommit(repo, tree, []plumbing.Hash{sc.Hash}, "add script")
	_ = repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/agentflow/exe", exe))

	// Ours: deletes dir/gone.txt and adds same.txt. Theirs: the same file, plus the script.
	branchOn(t, m, p, "agentflow/ours", setup, Change{Path: "dir/gone.txt", Deleted: true}, Change{Path: "same.txt", Content: []byte("s")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/ours", ""); err != nil {
		t.Fatal(err)
	}
	branchOn(t, m, p, "agentflow/theirs", exe.String(), Change{Path: "same.txt", Content: []byte("s")})
	if res, err := m.MergeBranch(ctx, p, "agentflow/theirs", "m"); err != nil || res.FastForward {
		t.Fatalf("merge: %+v %v", res, err)
	}
	mc := commitOf(t, m.Path(2), "refs/heads/main")
	if hasFile(mc, "dir/gone.txt") || !hasFile(mc, "same.txt") || !hasFile(mc, "keep.txt") {
		t.Fatal("merged tree is wrong")
	}
	f, err := mc.File("run.sh")
	if err != nil || f.Mode != filemode.Executable {
		t.Fatalf("script mode lost: %v", err)
	}
}

func TestMergeRemoteProjectAndPushDefault(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 3, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	if _, err := m.Save(ctx, p, runCommit(5)); err != nil {
		t.Fatal(err)
	}
	origMain := commitOf(t, remote, "refs/heads/main")
	bl, err := m.Branches(p)
	if err != nil || !bl.Remote || len(bl.Unmerged) != 1 || !bl.Unmerged[0].RecordsOnly || bl.Unpushed != 0 {
		t.Fatalf("branches: %+v %v", bl, err)
	}
	res, err := m.MergeBranch(ctx, p, "agentflow/run-5", "")
	if err != nil || !res.FastForward {
		t.Fatalf("merge: %+v %v", res, err)
	}
	// Merging never pushes, but later runs start from the merged local main
	// at once (issue #191): their tools read it and their branches build on it.
	if commitOf(t, remote, "refs/heads/main").Hash != origMain.Hash {
		t.Fatal("merge pushed")
	}
	if bl, _ := m.Branches(p); len(bl.Unmerged) != 0 || bl.Unpushed != 1 {
		t.Fatalf("after merge: %+v", bl)
	}
	if st, _ := m.Status(p); st.BaseCommit != res.Commit || st.BaseRef != "main" {
		t.Fatalf("run base %s %s, want the merged local main %s", st.BaseRef, st.BaseCommit, res.Commit)
	}
	if rs, err := m.Resolve(ctx, p, "agentflow/run-8", ""); err != nil || rs.Commit != res.Commit {
		t.Fatalf("tools of a new run read %+v %v, want %s", rs, err, res.Commit)
	}
	if a, err := m.Archive(ctx, p, "", "shop"); err != nil || a.Commit != res.Commit || a.Ref != "main" {
		t.Fatalf("download of the base: %s %s %v", a.Ref, a.Commit, err)
	}

	// Pushing needs permission.
	if _, err := m.PushDefault(ctx, p); !errors.Is(err, ErrPushNotAllowed) {
		t.Fatalf("push without permission: %v", err)
	}
	p.AllowPush = true
	pr, err := m.PushDefault(ctx, p)
	if err != nil || !pr.Pushed || pr.Changed {
		t.Fatalf("push: %+v %v", pr, err)
	}
	if commitOf(t, remote, "refs/heads/main").Hash.String() != res.Commit {
		t.Fatal("remote main not updated")
	}
	if _, err := m.PushDefault(ctx, p); !errors.Is(err, ErrNothingToPush) {
		t.Fatalf("second push: %v", err)
	}

	// The remote moves on while another merge waits: pushing merges it in
	// first (no force push), keeping both changes.
	rrepo, _ := git.PlainOpen(remote)
	rm := commitOf(t, remote, "refs/heads/main")
	blob, _ := writeBlob(rrepo, []byte("upstream\n"))
	tree, _ := putEntry(rrepo, rm.TreeHash, []string{"upstream.txt"}, &object.TreeEntry{Mode: filemode.Regular, Hash: blob})
	up, _ := m.writeCommit(rrepo, tree, []plumbing.Hash{rm.Hash}, "upstream change")
	_ = rrepo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", up))

	// Fetch before committing locally: the in-process test server cannot
	// negotiate a fetch when the client has commits it has never seen.
	if _, w, _, err := m.Check(ctx, p); err != nil || w != "" {
		t.Fatalf("fetch upstream change: %q %v", w, err)
	}
	branchOn(t, m, p, "agentflow/run-6", res.Commit, Change{Path: "feature.txt", Content: []byte("f")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-6", ""); err != nil {
		t.Fatal(err)
	}
	pr, err = m.PushDefault(ctx, p)
	if err != nil || !pr.Pushed {
		t.Fatalf("push after upstream change: %+v %v", pr, err)
	}
	final := commitOf(t, remote, "refs/heads/main")
	if !hasFile(final, "upstream.txt") || !hasFile(final, "feature.txt") {
		t.Fatal("pushed main lost a change")
	}
	upc, _ := rrepo.CommitObject(up)
	if ok, err := upc.IsAncestor(final); err != nil || !ok {
		t.Fatal("push was not a fast-forward of the remote")
	}
}

// TestStaleLocalDefaultNeverReachesRemote checks that a local default branch
// left from before the project had a remote is replaced by the remote's,
// so its history is never merged or pushed.
func TestStaleLocalDefaultNeverReachesRemote(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 7, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	run, err := m.Save(ctx, p, runCommit(1))
	if err != nil {
		t.Fatal(err)
	}
	// A local main with unrelated history, as left by the project's
	// local-only days (written after the fetch: the in-process test server
	// cannot serve a client holding commits it has never seen).
	repo, _ := git.PlainOpen(m.Path(7))
	blob, _ := writeBlob(repo, []byte("old"))
	tree, _ := writeTree(repo, []object.TreeEntry{{Name: "README.md", Mode: filemode.Regular, Hash: blob}})
	old, _ := m.writeCommit(repo, tree, nil, "old local history")
	_ = repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", old))

	if bl, err := m.Branches(p); err != nil || bl.Unpushed != 0 || bl.Diverged || len(bl.Unmerged) != 1 {
		t.Fatalf("branches with a stale local main: %+v %v", bl, err)
	}
	res, err := m.MergeBranch(ctx, p, "agentflow/run-1", "")
	if err != nil || !res.FastForward || res.Commit != run.Commit {
		t.Fatalf("merge: %+v %v", res, err)
	}
	mc := commitOf(t, m.Path(7), "refs/heads/main")
	if hasFile(mc, "README.md") || !hasFile(mc, "main.go") {
		t.Fatal("the old local history is still on main, ready to be pushed")
	}
	if ok, _ := isAncestor(repo, old, mc.Hash); ok {
		t.Fatal("main still contains the old local history")
	}
}

// TestTargetTipMergesDivergedOrigin checks that when both the local default
// branch and origin's have moved, origin is merged in first, and that a
// conflict leaves the local branch alone.
func TestTargetTipMergesDivergedOrigin(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 8, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	if _, err := m.Save(ctx, p, runCommit(1)); err != nil {
		t.Fatal(err)
	}
	repo, _ := git.PlainOpen(m.Path(8))
	originRef := plumbing.NewRemoteReferenceName("origin", "main")
	o, _ := repo.Reference(originRef, true)
	commitWith := func(parent plumbing.Hash, name, content string) plumbing.Hash {
		t.Helper()
		pc, _ := repo.CommitObject(parent)
		blob, _ := writeBlob(repo, []byte(content))
		tree, err := putEntry(repo, pc.TreeHash, []string{name}, &object.TreeEntry{Mode: filemode.Regular, Hash: blob})
		if err != nil {
			t.Fatal(err)
		}
		h, _ := m.writeCommit(repo, tree, []plumbing.Hash{parent}, "add "+name)
		return h
	}
	local := commitWith(o.Hash(), "a.txt", "local")
	_ = repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", local))

	// A conflicting origin change: refused, local untouched.
	_ = repo.Storer.SetReference(plumbing.NewHashReference(originRef, commitWith(o.Hash(), "a.txt", "upstream")))
	var conflict *ConflictError
	if _, err := m.targetTip(repo, p); !errors.As(err, &conflict) {
		t.Fatalf("conflict: %v", err)
	}
	if ref, _ := repo.Reference("refs/heads/main", true); ref.Hash() != local {
		t.Fatal("a refused origin merge moved main")
	}
	bl, _ := m.Branches(p)
	if !bl.Diverged || bl.Unpushed != 1 || bl.Behind != 1 {
		t.Fatalf("diverged status: %+v", bl)
	}

	// A clean origin change is merged in.
	_ = repo.Storer.SetReference(plumbing.NewHashReference(originRef, commitWith(o.Hash(), "b.txt", "upstream")))
	tip, err := m.targetTip(repo, p)
	if err != nil {
		t.Fatal(err)
	}
	mc, _ := repo.CommitObject(tip)
	if len(mc.ParentHashes) != 2 || !hasFile(mc, "a.txt") || !hasFile(mc, "b.txt") {
		t.Fatalf("origin merge: %+v", mc)
	}
	if ref, _ := repo.Reference("refs/heads/main", true); ref.Hash() != tip {
		t.Fatal("main not moved to the origin merge")
	}
}

// TestRunBaseWithRemote checks issue #191: for a project with a remote, a new
// run starts from the local default branch when it holds merges the remote
// lacks (ahead or diverged), and from origin/<default> when the local branch
// is missing, behind, equal or unrelated. Without a fetched remote branch
// there is no base, whatever the local branch holds.
func TestRunBaseWithRemote(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 4, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	if _, err := m.Save(ctx, p, runCommit(1)); err != nil {
		t.Fatal(err)
	}
	repo, err := git.PlainOpen(m.Path(p.ID))
	if err != nil {
		t.Fatal(err)
	}
	origin := commitOf(t, m.Path(p.ID), "refs/remotes/origin/main")
	commit := func(parents []plumbing.Hash, name string) plumbing.Hash {
		t.Helper()
		blob, _ := writeBlob(repo, []byte(name))
		tree, err := writeTree(repo, []object.TreeEntry{{Name: name, Mode: filemode.Regular, Hash: blob}})
		if err != nil {
			t.Fatal(err)
		}
		h, err := m.writeCommit(repo, tree, parents, name)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	setRef := func(name string, h plumbing.Hash) {
		t.Helper()
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(name), h)); err != nil {
			t.Fatal(err)
		}
	}
	ahead := commit([]plumbing.Hash{origin.Hash}, "merged.txt")
	upstream := commit([]plumbing.Hash{origin.Hash}, "upstream.txt")
	stray := commit(nil, "stray.txt")

	for _, c := range []struct {
		name          string
		local, origin plumbing.Hash
		want          plumbing.Hash
		wantRef       string
	}{
		{"no local branch", plumbing.ZeroHash, origin.Hash, origin.Hash, "origin/main"},
		{"equal", origin.Hash, origin.Hash, origin.Hash, "origin/main"},
		{"local ahead (unpushed merges)", ahead, origin.Hash, ahead, "main"},
		{"local behind", origin.Hash, upstream, upstream, "origin/main"},
		{"diverged", ahead, upstream, ahead, "main"},
		{"unrelated local history", stray, origin.Hash, origin.Hash, "origin/main"},
	} {
		if c.local.IsZero() {
			_ = repo.Storer.RemoveReference("refs/heads/main")
		} else {
			setRef("refs/heads/main", c.local)
		}
		setRef("refs/remotes/origin/main", c.origin)
		name, h, err := remoteBase(repo, p)
		if err != nil || h != c.want || name.Short() != c.wantRef {
			t.Errorf("%s: base %s %s %v, want %s %s", c.name, name.Short(), h, err, c.wantRef, c.want)
		}
		if st, err := m.Status(p); err != nil || st.BaseCommit != c.want.String() {
			t.Errorf("%s: status base %s %v", c.name, st.BaseCommit, err)
		}
	}

	// A saved run branch builds on the unpushed merges.
	setRef("refs/heads/main", ahead)
	setRef("refs/remotes/origin/main", origin.Hash)
	if _, err := m.Save(ctx, p, runCommit(2)); err != nil {
		t.Fatal(err)
	}
	if c := commitOf(t, m.Path(p.ID), "refs/heads/agentflow/run-2"); len(c.ParentHashes) != 1 || c.ParentHashes[0] != ahead {
		t.Fatalf("run-2 starts from %v, want %s", c.ParentHashes, ahead)
	}

	// Never fetched: the local branch alone is no base.
	setRef("refs/heads/main", ahead)
	_ = repo.Storer.RemoveReference("refs/remotes/origin/main")
	if _, h, err := remoteBase(repo, p); err != nil || !h.IsZero() {
		t.Fatalf("without origin/main: %s %v", h, err)
	}
}
