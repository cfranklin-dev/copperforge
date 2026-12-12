package gitrepo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// TestPromoteLocalProject covers dev -> prod promotion (issue #111) on a
// local-only project: prod is created at the dev tip, a second promotion
// with nothing new is refused, later dev commits fast-forward prod, a
// commit made on prod alone makes the next promotion a merge, and a
// conflict writes nothing. Pushing is never attempted without a remote.
func TestPromoteLocalProject(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", AllowPush: true}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := m.ProdStatus(p, "prod"); err != nil || st.DevTip != start.Commit || st.ProdTip != "" || st.Ahead != 1 {
		t.Fatalf("status before: %+v %v", st, err)
	}
	res, err := m.Promote(ctx, p, "prod", true)
	if err != nil || !res.Created || res.Commit != start.Commit || res.Pushed || res.Commits != 1 {
		t.Fatalf("first promote: %+v %v", res, err)
	}
	if _, err := m.Promote(ctx, p, "prod", true); !errors.Is(err, ErrNothingToPromote) {
		t.Fatalf("promote again: %v", err)
	}

	branchOn(t, m, p, "agentflow/run-1", start.Commit, Change{Path: "a.txt", Content: []byte("a\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.ProdStatus(p, "prod"); st.Ahead != 1 || st.ProdTip != start.Commit {
		t.Fatalf("status after a merge: %+v", st)
	}
	res, err = m.Promote(ctx, p, "prod", false)
	if err != nil || !res.FastForward || res.Created || res.Previous != start.Commit || readAt(t, m, p, "prod", "a.txt") != "a\n" {
		t.Fatalf("fast-forward: %+v %v", res, err)
	}

	// A hotfix made on prod alone: the next promotion merges.
	hot := branchOn(t, m, p, "agentflow/run-2", res.Commit, Change{Path: "hotfix.txt", Content: []byte("fix\n")})
	setRef(t, m, p, "refs/heads/prod", hot)
	branchOn(t, m, p, "agentflow/run-3", res.Commit, Change{Path: "b.txt", Content: []byte("b\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-3", ""); err != nil {
		t.Fatal(err)
	}
	res, err = m.Promote(ctx, p, "prod", false)
	if err != nil || res.FastForward {
		t.Fatalf("merge promote: %+v %v", res, err)
	}
	mc := commitOf(t, m.Path(1), "refs/heads/prod")
	if len(mc.ParentHashes) != 2 || !hasFile(mc, "hotfix.txt") || !hasFile(mc, "b.txt") || mc.Message != "Promote main to prod" {
		t.Fatalf("merge commit: %+v", mc)
	}

	// Conflicting changes on both: nothing is written.
	c1 := branchOn(t, m, p, "agentflow/run-4", mc.Hash.String(), Change{Path: "a.txt", Content: []byte("prod a\n")})
	setRef(t, m, p, "refs/heads/prod", c1)
	branchOn(t, m, p, "agentflow/run-5", readRef(t, m, p, "refs/heads/main"), Change{Path: "a.txt", Content: []byte("dev a\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-5", ""); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := m.Promote(ctx, p, "prod", false); !errors.As(err, &conflict) {
		t.Fatalf("conflict: %v", err)
	}
	if readRef(t, m, p, "refs/heads/prod") != c1 {
		t.Fatal("a refused promotion moved prod")
	}

	for _, bad := range []string{"main", "agentflow/prod", "agentflow", "../x", "a b", "x.lock", ""} {
		if _, err := m.Promote(ctx, p, bad, false); err == nil {
			t.Errorf("promote to %q succeeded", bad)
		}
	}
}

// TestPromoteRemoteProjectPushes covers a remote project: prod starts from
// origin's dev branch and is pushed only when pushing is allowed.
func TestPromoteRemoteProjectPushes(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 2, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	origMain := commitOf(t, remote, "refs/heads/main")

	res, err := m.Promote(ctx, p, "prod", true) // not allowed: stays local
	if err != nil || !res.Created || res.Pushed || res.Commit != origMain.Hash.String() {
		t.Fatalf("promote without push permission: %+v %v", res, err)
	}
	if r, _ := git.PlainOpen(remote); r != nil {
		if _, err := r.Reference("refs/heads/prod", true); err == nil {
			t.Fatal("prod pushed without permission")
		}
	}

	m2 := New(t.TempDir(), "", "")
	p.AllowPush = true
	res, err = m2.Promote(ctx, p, "release", true)
	if err != nil || !res.Pushed || res.Warning != "" {
		t.Fatalf("promote with push: %+v %v", res, err)
	}
	if commitOf(t, remote, "refs/heads/release").Hash != origMain.Hash {
		t.Fatal("remote release not created at main")
	}
}

// TestTarballAndReadTree covers the files a deployment uploads and the
// security review reads: run records are left out, modes are kept, and
// binary or oversized files are listed but not read.
func TestTarballAndReadTree(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 3, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	branchOn(t, m, p, "agentflow/run-1", start.Commit,
		Change{Path: "app/main.go", Content: []byte("package main\n")},
		Change{Path: "logo.png", Content: []byte{0x89, 'P', 'N', 'G', 0, 1, 2}},
		Change{Path: "big.txt", Content: bytes.Repeat([]byte("x"), 2000)})
	saved, err := m.Save(ctx, p, runCommit(1)) // run records on top
	if err != nil {
		t.Fatal(err)
	}
	commit := saved.Commit

	data, err := m.Tarball(ctx, p.ID, commit)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	if got["app/main.go"] != "package main\n" || got["README.md"] == "" || len(got["big.txt"]) != 2000 {
		t.Fatalf("tarball: %v", keys(got))
	}
	for name := range got {
		if strings.HasPrefix(name, ".agentflow") {
			t.Fatalf("tarball has run records: %s", name)
		}
	}

	tf, err := m.ReadTree(ctx, p.ID, commit, 1000, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, f := range tf.Files {
		why[f.Path] = f.Skipped
		if strings.HasPrefix(f.Path, ".agentflow") {
			t.Fatal("review reads run records")
		}
	}
	if why["app/main.go"] != "" || why["logo.png"] != "binary" || why["big.txt"] != "too large" {
		t.Fatalf("read tree: %v", why)
	}
	if _, err := m.Tarball(ctx, p.ID, "main"); err == nil {
		t.Fatal("tarball of a non-hash")
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func setRef(t *testing.T, m *Manager, p Project, ref, hash string) {
	t.Helper()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.ReferenceName(ref), plumbing.NewHash(hash))); err != nil {
		t.Fatal(err)
	}
}

func readRef(t *testing.T, m *Manager, p Project, ref string) string {
	t.Helper()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Reference(plumbing.ReferenceName(ref), true)
	if err != nil {
		t.Fatal(err)
	}
	return r.Hash().String()
}

// TestProdStatusWait: ProdStatus gives up on a held repository lock
// (pages), ProdStatusWait waits for it, so background deployments after a
// merge or pull are not dropped while something else uses the repository.
func TestProdStatusWait(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	unlock := m.lock(p.ID)
	if _, err := m.ProdStatus(p, "prod"); !errors.Is(err, ErrBusy) {
		t.Fatalf("ProdStatus with the lock held: %v", err)
	}
	type result struct {
		st  ProdStatus
		err error
	}
	done := make(chan result, 1)
	go func() {
		st, err := m.ProdStatusWait(p, "prod")
		done <- result{st, err}
	}()
	select {
	case r := <-done:
		t.Fatalf("ProdStatusWait did not wait for the lock: %+v", r)
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	select {
	case r := <-done:
		if r.err != nil || r.st.DevTip != start.Commit {
			t.Fatalf("ProdStatusWait: %+v %v", r.st, r.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("ProdStatusWait still waiting after the lock was released")
	}
}
