package gitrepo

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

func TestMain(m *testing.M) {
	// go-git's file:// transport shells out to git-upload-pack; serve local
	// "remotes" in-process instead so tests need no git binary.
	client.InstallProtocol("file", server.NewClient(server.DefaultLoader))
	os.Exit(m.Run())
}

// newRemote creates a bare repository at dir with one commit on main.
func newRemote(t *testing.T, withCommit bool) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote.git")
	repo, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if !withCommit {
		return dir
	}
	m := New(t.TempDir(), "Dev", "dev@example.com")
	blob, _ := writeBlob(repo, []byte("package main\n"))
	tree, _ := writeTree(repo, []object.TreeEntry{{Name: "main.go", Mode: filemode.Regular, Hash: blob}})
	c, err := m.writeCommit(repo, tree, nil, "initial")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", c)); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runCommit(id int64, files ...File) Commit {
	if len(files) == 0 {
		files = []File{{Name: "README.md", Content: []byte("summary")}, {Name: "01-plan.md", Content: []byte("the plan")}}
	}
	return Commit{Branch: RunBranch(id), Dir: ".agentflow/runs/" + itoa(id), Files: files, Message: "Run"}
}

func itoa(n int64) string { return strings.TrimPrefix(RunBranch(n), "agentflow/run-") }

func commitOf(t *testing.T, repoDir, ref string) *object.Commit {
	t.Helper()
	repo, err := git.PlainOpen(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := repo.Reference(plumbing.ReferenceName(ref), true)
	if err != nil {
		t.Fatalf("ref %s: %v", ref, err)
	}
	c, err := repo.CommitObject(r.Hash())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func hasFile(c *object.Commit, name string) bool {
	_, err := c.File(name)
	return err == nil
}

func TestLocalRepositoryStartsWithReadme(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "trunk"}
	res, err := m.Save(context.Background(), p, runCommit(7))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Pushed || res.Warning != "" || len(res.Commit) != 40 || res.Branch != "agentflow/run-7" {
		t.Fatalf("result %+v", res)
	}
	c := commitOf(t, m.Path(1), "refs/heads/agentflow/run-7")
	if c.Author.Name != "Copperforge" || len(c.ParentHashes) != 1 {
		t.Fatalf("commit author %q parents %d", c.Author.Name, len(c.ParentHashes))
	}
	if !hasFile(c, "README.md") || !hasFile(c, ".agentflow/runs/7/01-plan.md") {
		t.Fatal("run files or README missing")
	}
	base := commitOf(t, m.Path(1), "refs/heads/trunk")
	if c.ParentHashes[0] != base.Hash {
		t.Fatal("run branch does not start from the default branch")
	}
	got, err := m.ReadFile(1, "agentflow/run-7", ".agentflow/runs/7/01-plan.md")
	if err != nil || string(got) != "the plan" {
		t.Fatalf("ReadFile = %q, %v", got, err)
	}
	st, err := m.Status(p)
	if err != nil || !st.Exists || st.RunBranches != 1 || st.LatestBranch != "agentflow/run-7" || st.BaseRef != "trunk" {
		t.Fatalf("status %+v %v", st, err)
	}
}

func TestSaveIsIdempotentAndReplacesRunDirectory(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	ctx := context.Background()
	first, err := m.Save(ctx, p, runCommit(1))
	if err != nil {
		t.Fatal(err)
	}
	again, err := m.Save(ctx, p, runCommit(1))
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed || again.Commit != first.Commit {
		t.Fatalf("re-saving identical content made a commit: %+v", again)
	}
	retry, err := m.Save(ctx, p, runCommit(1, File{Name: "README.md", Content: []byte("v2")}, File{Name: "02-build.md", Content: []byte("b")}))
	if err != nil {
		t.Fatal(err)
	}
	c := commitOf(t, m.Path(1), "refs/heads/agentflow/run-1")
	if !retry.Changed || c.ParentHashes[0].String() != first.Commit {
		t.Fatal("retry should add a commit on top of the run branch")
	}
	if hasFile(c, ".agentflow/runs/1/01-plan.md") || !hasFile(c, ".agentflow/runs/1/02-build.md") {
		t.Fatal("run directory was not replaced")
	}
	// A second run keeps the first run's files out of its branch.
	if _, err := m.Save(ctx, p, runCommit(2)); err != nil {
		t.Fatal(err)
	}
	if hasFile(commitOf(t, m.Path(1), "refs/heads/agentflow/run-2"), ".agentflow/runs/1/README.md") {
		t.Fatal("run 2 should branch from the default branch, not from run 1")
	}
}

func TestRemoteBaseAndPush(t *testing.T) {
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 3, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	res, err := m.Save(context.Background(), p, runCommit(5))
	if err != nil {
		t.Fatal(err)
	}
	if res.Pushed || res.Warning != "" {
		t.Fatalf("result %+v", res)
	}
	// Saving never pushes, even when pushing is allowed (issue #20).
	repo, _ := git.PlainOpen(remote)
	if _, err := repo.Reference("refs/heads/agentflow/run-5", false); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatal("Save pushed the branch")
	}
	if pr, err := m.Push(context.Background(), p, "agentflow/run-5"); err != nil || !pr.Pushed || pr.Commit != res.Commit {
		t.Fatalf("push: %+v %v", pr, err)
	}
	pushed := commitOf(t, remote, "refs/heads/agentflow/run-5")
	if pushed.Hash.String() != res.Commit {
		t.Fatal("remote branch does not point at the saved commit")
	}
	main := commitOf(t, remote, "refs/heads/main")
	if pushed.ParentHashes[0] != main.Hash || !hasFile(pushed, "main.go") || !hasFile(pushed, ".agentflow/runs/5/01-plan.md") {
		t.Fatal("run branch should be the remote's main plus the run files")
	}

	// A retry fast-forwards the pushed branch.
	res2, err := m.Save(context.Background(), p, runCommit(5, File{Name: "README.md", Content: []byte("retried")}))
	if err != nil || res2.Pushed || !res2.Changed {
		t.Fatalf("retry: %+v %v", res2, err)
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-5"); err != nil {
		t.Fatal(err)
	}
	if commitOf(t, remote, "refs/heads/agentflow/run-5").Hash.String() != res2.Commit {
		t.Fatal("retry was not pushed")
	}
	st, _ := m.Status(p)
	if st.BaseRef != "origin/main" || st.BaseCommit != main.Hash.String() {
		t.Fatalf("status %+v", st)
	}
}

func TestPushDisabledKeepsBranchLocal(t *testing.T) {
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 3, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}}
	res, err := m.Save(context.Background(), p, runCommit(1))
	if err != nil || res.Pushed {
		t.Fatalf("%+v %v", res, err)
	}
	if !hasFile(commitOf(t, m.Path(3), "refs/heads/agentflow/run-1"), "main.go") {
		t.Fatal("local branch should still be based on the remote")
	}
	repo, _ := git.PlainOpen(remote)
	if _, err := repo.Reference("refs/heads/agentflow/run-1", false); !errors.Is(err, plumbing.ErrReferenceNotFound) {
		t.Fatal("branch was pushed although push is disabled")
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-1"); !errors.Is(err, ErrPushNotAllowed) {
		t.Fatalf("push with pushing off: %v", err)
	}
	local := Project{ID: 4, Name: "L", DefaultBranch: "main", AllowPush: true}
	if _, err := m.Push(context.Background(), local, "agentflow/run-1"); !errors.Is(err, ErrNoRemote) {
		t.Fatalf("push without remote: %v", err)
	}
	if _, err := m.Push(context.Background(), p, "main"); err == nil {
		t.Fatal("pushed a non-Copperforge branch")
	}
}

func TestEmptyRemoteReceivesFirstBranch(t *testing.T) {
	remote := newRemote(t, false)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	res, err := m.Save(context.Background(), p, runCommit(1))
	if err != nil || res.Warning != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-1"); err != nil {
		t.Fatal(err)
	}
	if c := commitOf(t, remote, "refs/heads/agentflow/run-1"); len(c.ParentHashes) != 0 {
		t.Fatal("expected an orphan commit on an empty remote")
	}
}

func TestUnreachableRemote(t *testing.T) {
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	missing := filepath.Join(t.TempDir(), "missing.git")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: missing}, AllowPush: true}

	// Never fetched: nothing to base the run on, so nothing is committed.
	res, err := m.Save(context.Background(), p, runCommit(1))
	if !errors.Is(err, ErrNeverFetched) || !strings.Contains(err.Error(), "fetch from remote failed") || res.Commit != "" {
		t.Fatalf("never-fetched remote: %+v %v", res, err)
	}
	if st, _ := m.Status(p); st.RunBranches != 0 {
		t.Fatal("an orphan run branch was created")
	}

	// Once the remote works, saving again builds on its default branch.
	p.Remote.URL = remote
	if res, err = m.Save(context.Background(), p, runCommit(1)); err != nil {
		t.Fatalf("after fixing the remote: %+v %v", res, err)
	}
	if !hasFile(commitOf(t, m.Path(1), "refs/heads/agentflow/run-1"), "main.go") {
		t.Fatal("run branch should start from the remote's main")
	}

	// Remote down after a successful fetch: saved on the last known base.
	if err := os.Rename(remote, remote+".gone"); err != nil {
		t.Fatal(err)
	}
	res, err = m.Save(context.Background(), p, runCommit(2))
	if err != nil || res.Pushed || !strings.Contains(res.Warning, "fetch from remote failed") {
		t.Fatalf("remote down: %+v %v", res, err)
	}
	if !hasFile(commitOf(t, m.Path(1), "refs/heads/agentflow/run-2"), "main.go") {
		t.Fatal("run 2 should use the last fetched base")
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-2"); err == nil || !strings.Contains(err.Error(), "push failed") {
		t.Fatalf("push to a missing remote: %v", err)
	}
}

func TestLocalHistoryNeverBecomesRemoteBase(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	if _, err := m.Save(context.Background(), p, runCommit(1)); err != nil { // creates a local README commit on main
		t.Fatal(err)
	}
	remote := newRemote(t, false) // empty
	p.Remote.URL, p.AllowPush = remote, true
	if _, err := m.Save(context.Background(), p, runCommit(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-2"); err != nil {
		t.Fatal(err)
	}
	c := commitOf(t, remote, "refs/heads/agentflow/run-2")
	if len(c.ParentHashes) != 0 || hasFile(c, "README.md") {
		t.Fatal("the local README commit was pushed to the remote")
	}
}

func TestChangingRemoteDropsOldHistory(t *testing.T) {
	a, b := newRemote(t, true), newRemote(t, false)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: a}, AllowPush: true}
	if _, err := m.Save(context.Background(), p, runCommit(1)); err != nil {
		t.Fatal(err)
	}
	p.Remote.URL = b
	res, err := m.Save(context.Background(), p, runCommit(2))
	if err != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := m.Push(context.Background(), p, "agentflow/run-2"); err != nil {
		t.Fatal(err)
	}
	if hasFile(commitOf(t, b, "refs/heads/agentflow/run-2"), "main.go") {
		t.Fatal("the old remote's history leaked into the new remote")
	}
	// Removing the remote falls back to a local default branch.
	p.Remote.URL = ""
	if _, err := m.Save(context.Background(), p, runCommit(3)); err != nil {
		t.Fatal(err)
	}
	if !hasFile(commitOf(t, m.Path(1), "refs/heads/agentflow/run-3"), "README.md") {
		t.Fatal("local base README missing")
	}
}

func TestConcurrentSavesOnOneProject(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := int64(1); i <= 8; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			_, err := m.Save(context.Background(), p, runCommit(id))
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := m.Status(p); st.RunBranches != 8 {
		t.Fatalf("run branches = %d", st.RunBranches)
	}
}

func TestRemove(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 9, Name: "Shop", DefaultBranch: "main"}
	if _, err := m.Save(context.Background(), p, runCommit(1)); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove(9); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Status(p); st.Exists {
		t.Fatal("repository still exists")
	}
}

func TestRejectsUnsafeNames(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	for _, c := range []Commit{
		{Branch: "main", Dir: "x", Files: []File{{Name: "a", Content: nil}}},
		{Branch: "agentflow/../main", Dir: "x", Files: []File{{Name: "a"}}},
		{Branch: "agentflow/run-1", Dir: "../x", Files: []File{{Name: "a"}}},
		{Branch: "agentflow/run-1", Dir: ".git/hooks", Files: []File{{Name: "a"}}},
		{Branch: "agentflow/run-1", Dir: "x", Files: []File{{Name: "a/b"}}},
	} {
		if _, err := m.Save(context.Background(), p, c); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestAuthMethods(t *testing.T) {
	a := newAuthState(Remote{URL: "https://git.example.com/o/r.git", Token: "s3cret"})
	m, err := a.method()
	if err != nil {
		t.Fatal(err)
	}
	if b, ok := m.(*githttp.BasicAuth); !ok || b.Password != "s3cret" || b.Username == "" {
		t.Fatalf("auth %#v", m)
	}
	if got := a.scrub("auth failed for s3cret"); strings.Contains(got, "s3cret") {
		t.Fatalf("token not scrubbed: %q", got)
	}
	if m, _ := newAuthState(Remote{URL: "https://git.example.com/o/r.git"}).method(); m != nil {
		t.Fatal("anonymous HTTPS should send no credentials")
	}
	if _, err := newAuthState(Remote{URL: "git@git.example.com:o/r.git"}).method(); err == nil {
		t.Fatal("SSH without a key should fail")
	}

	priv, pub, err := GenerateDeployKey("agentflow-test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pub, "ssh-ed25519 ") || !strings.HasSuffix(pub, " agentflow-test") {
		t.Fatalf("public key %q", pub)
	}
	m, err = newAuthState(Remote{URL: "ssh://forge@git.example.com:222/o/r.git", SSHKey: priv}).method()
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := m.(*gitssh.PublicKeys); !ok || k.User != "forge" || k.HostKeyCallback == nil {
		t.Fatalf("ssh auth %#v", m)
	}
	if !IsSSH("git@h:o/r.git") || !IsSSH("ssh://h/o/r") || IsSSH("https://h/o/r") || !IsHTTP("http://h/r") {
		t.Fatal("URL classification")
	}
}

func TestHostKeyTrustOnFirstUse(t *testing.T) {
	newKey := func() ssh.PublicKey {
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		k, _ := ssh.NewPublicKey(pub)
		return k
	}
	k1, k2 := newKey(), newKey()

	a := newAuthState(Remote{})
	if err := a.hostKeyCallback("git.example.com:22", nil, k1); err != nil || a.learned == "" {
		t.Fatalf("first contact: %v, learned %q", err, a.learned)
	}
	if err := a.hostKeyCallback("git.example.com:22", nil, k2); err == nil {
		t.Fatal("a different key within the same operation must be rejected")
	}
	pinned := a.learned
	host, fp := HostKeyFingerprint(pinned)
	if host != "git.example.com:22" || fp != ssh.FingerprintSHA256(k1) {
		t.Fatalf("fingerprint %q %q", host, fp)
	}

	b := newAuthState(Remote{HostKey: pinned})
	if err := b.hostKeyCallback("git.example.com:22", nil, k1); err != nil || b.learned != "" {
		t.Fatalf("pinned key rejected: %v", err)
	}
	if err := b.hostKeyCallback("git.example.com:22", nil, k2); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed key accepted: %v", err)
	}
	c := newAuthState(Remote{HostKey: pinned})
	if err := c.hostKeyCallback("other.example.com:22", nil, k2); err != nil || !strings.HasPrefix(c.learned, "other.example.com:22 ") {
		t.Fatalf("new host after URL change: %v %q", err, c.learned)
	}
}

func TestStatusDoesNotWaitForBusyRepository(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	if _, err := m.Save(context.Background(), p, runCommit(1)); err != nil {
		t.Fatal(err)
	}
	unlock := m.lock(1) // simulate a long fetch or push
	st, err := m.Status(p)
	unlock()
	if err != nil || !st.Busy || st.Path == "" {
		t.Fatalf("busy status %+v %v", st, err)
	}
	if st, _ := m.Status(p); st.Busy || st.RunBranches != 1 {
		t.Fatalf("status after unlock %+v", st)
	}
}
