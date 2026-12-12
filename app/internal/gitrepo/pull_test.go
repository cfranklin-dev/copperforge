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

// outsideCommit adds a commit to branch on the bare remote, as a person
// pushing from elsewhere would (issue #141).
func outsideCommit(t *testing.T, m *Manager, remote, branch, name string, parent plumbing.Hash) plumbing.Hash {
	t.Helper()
	rrepo, err := git.PlainOpen(remote)
	if err != nil {
		t.Fatal(err)
	}
	var base plumbing.Hash
	var parents []plumbing.Hash
	if !parent.IsZero() {
		c, err := rrepo.CommitObject(parent)
		if err != nil {
			t.Fatal(err)
		}
		base, parents = c.TreeHash, []plumbing.Hash{parent}
	}
	blob, _ := writeBlob(rrepo, []byte(name+"\n"))
	tree, err := putEntry(rrepo, base, []string{name}, &object.TreeEntry{Mode: filemode.Regular, Hash: blob})
	if err != nil {
		t.Fatal(err)
	}
	h, err := m.writeCommit(rrepo, tree, parents, "outside "+name)
	if err != nil {
		t.Fatal(err)
	}
	if err := rrepo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(branch), h)); err != nil {
		t.Fatal(err)
	}
	return h
}

// TestPull covers automatic sync's pull (issue #141): a fast-forward to
// commits pushed elsewhere, nothing to do when the remote has nothing new,
// a branch Copperforge does not have yet (prod pushed from outside), a
// branch the remote lacks, and unrelated histories, which are never reset.
func TestPull(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 9, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}

	first, err := m.Pull(ctx, p, "main") // first sync creates local main
	orig := commitOf(t, remote, "refs/heads/main").Hash
	if err != nil || !first.Changed || first.Before != "" || first.After != orig.String() {
		t.Fatalf("first pull: %+v %v", first, err)
	}
	if again, err := m.Pull(ctx, p, "main"); err != nil || again.Changed || again.After != orig.String() {
		t.Fatalf("pull with nothing new: %+v %v", again, err)
	}

	up := outsideCommit(t, m, remote, "main", "outside.txt", orig)
	res, err := m.Pull(ctx, p, "main")
	if err != nil || !res.Changed || res.Merged || res.Before != orig.String() || res.After != up.String() {
		t.Fatalf("fast-forward pull: %+v %v", res, err)
	}
	if tip, _ := m.DefaultTip(p.ID, "main"); tip != up.String() {
		t.Fatalf("local main at %s, want %s", tip, up)
	}

	prod := outsideCommit(t, m, remote, "prod", "release.txt", up)
	if res, err := m.Pull(ctx, p, "prod"); err != nil || !res.Changed || res.After != prod.String() {
		t.Fatalf("pull of a new prod: %+v %v", res, err)
	}
	if res, err := m.Pull(ctx, p, "staging"); err != nil || res.Changed {
		t.Fatalf("pull of a branch the remote lacks: %+v %v", res, err)
	}

	// A remote branch rewritten with unrelated history is refused, and the
	// local branch keeps its commits.
	outsideCommit(t, m, remote, "main", "rewritten.txt", plumbing.ZeroHash)
	if _, err := m.Pull(ctx, p, "main"); !errors.Is(err, ErrUnrelatedHistory) {
		t.Fatalf("unrelated history: %v", err)
	}
	if tip, _ := m.DefaultTip(p.ID, "main"); tip != up.String() {
		t.Fatal("unrelated history moved local main")
	}
	if _, err := m.Pull(ctx, Project{ID: 10, DefaultBranch: "main"}, "main"); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("no remote: %v", err)
	}
}

// TestPullDiverged covers both sides having new commits: a clean merge
// commit pushed back to the remote, and a conflict that changes nothing.
func TestPullDiverged(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 11, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	if _, err := m.Pull(ctx, p, "main"); err != nil {
		t.Fatal(err)
	}
	orig := commitOf(t, remote, "refs/heads/main").Hash

	// Clean: Copperforge merged a run touching one file, someone pushed
	// another. The in-process test server cannot negotiate a fetch when the
	// client has commits it has never seen, so the outside commit is
	// fetched before committing locally; Pull then finds them diverged.
	up := outsideCommit(t, m, remote, "main", "outside.txt", orig)
	fetchOnly(t, m, p)
	setLocal(t, m, p, branchOn(t, m, p, "agentflow/run-1", orig.String(), Change{Path: "inside.txt", Content: []byte("in\n")}))
	local, _ := m.DefaultTip(p.ID, "main")
	res, err := m.Pull(ctx, p, "main")
	if err != nil || !res.Changed || !res.Merged || !res.Pushed || res.Before != local {
		t.Fatalf("diverged pull: %+v %v", res, err)
	}
	final := commitOf(t, remote, "refs/heads/main")
	if final.Hash.String() != res.After || !hasFile(final, "inside.txt") || !hasFile(final, "outside.txt") {
		t.Fatal("remote main is not the merge of both sides")
	}
	if ok, _ := commitOfHash(t, remote, up).IsAncestor(final); !ok {
		t.Fatal("merge push was not a fast-forward of the remote")
	}

	// Conflict: the same file changed on both sides.
	remoteBefore := outsideCommit(t, m, remote, "main", "shared.txt", final.Hash)
	fetchOnly(t, m, p)
	setLocal(t, m, p, branchOn(t, m, p, "agentflow/run-2", res.After, Change{Path: "shared.txt", Content: []byte("ours\n")}))
	local, _ = m.DefaultTip(p.ID, "main")
	if _, err := m.Pull(ctx, p, "main"); err == nil {
		t.Fatal("conflicting pull succeeded")
	}
	if tip, _ := m.DefaultTip(p.ID, "main"); tip != local {
		t.Fatal("conflicting pull moved local main")
	}
	if commitOf(t, remote, "refs/heads/main").Hash != remoteBefore {
		t.Fatal("conflicting pull pushed")
	}
}

func commitOfHash(t *testing.T, repoDir string, h plumbing.Hash) *object.Commit {
	t.Helper()
	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := repo.CommitObject(h)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// fetchOnly updates origin/* without moving local branches.
func fetchOnly(t *testing.T, m *Manager, p Project) {
	t.Helper()
	repo, err := m.open(p)
	if err != nil {
		t.Fatal(err)
	}
	if w, reached := fetch(context.Background(), repo, p, newAuthState(p.Remote)); !reached || w != "" {
		t.Fatalf("fetch: %q", w)
	}
}

// setLocal moves local main to commit, as a merge made before the remote
// moved would have (MergeBranch itself merges origin in first).
func setLocal(t *testing.T, m *Manager, p Project, commit string) {
	t.Helper()
	repo, err := m.open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(commit))); err != nil {
		t.Fatal(err)
	}
}
