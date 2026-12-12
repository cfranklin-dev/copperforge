package gitrepo

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"copperforge/internal/repotools"
	"copperforge/internal/store"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func TestCleanPath(t *testing.T) {
	good := map[string]string{"a.go": "a.go", "./src/x.go": "src/x.go", "src//y.go": "src/y.go", " docs/a.md ": "docs/a.md"}
	for in, want := range good {
		if got, err := CleanPath(in); err != nil || got != want {
			t.Errorf("CleanPath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "/etc/passwd", "../x", "a/../../x", ".git/config", "a/.GIT/x", "a\\b", "a\x00b",
		".agentflow/runs/1/README.md", ".agentflow", "x\ny"} {
		if got, err := CleanPath(bad); err == nil {
			t.Errorf("CleanPath(%q) = %q, want error", bad, got)
		}
	}
}

func TestCommitChangesNestedAndDeletes(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	res, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil || res.Commit == "" || res.Branch {
		t.Fatalf("resolve: %+v %v", res, err)
	}
	c1, err := m.CommitChanges(ctx, p, "agentflow/run-1", res.Commit, []Change{
		{Path: "src/app/main.go", Content: []byte("package main\n")},
		{Path: "docs/x.md", Content: []byte("x")},
	}, "add")
	if err != nil || !c1.Changed {
		t.Fatalf("commit: %+v %v", c1, err)
	}
	files, _ := m.ListAt(1, c1.Commit, "")
	if want := []string{"README.md", "docs/x.md", "src/app/main.go"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("files = %v", files)
	}
	if sub, _ := m.ListAt(1, c1.Commit, "src"); !reflect.DeepEqual(sub, []string{"src/app/main.go"}) {
		t.Fatalf("src = %v", sub)
	}
	if b, err := m.ReadAt(1, c1.Commit, "src/app/main.go"); err != nil || string(b) != "package main\n" {
		t.Fatalf("read = %q %v", b, err)
	}
	if _, err := m.ReadAt(1, c1.Commit, "nope.go"); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("missing file err = %v", err)
	}
	// The branch now exists: Resolve returns its tip.
	if r2, _ := m.Resolve(ctx, p, "agentflow/run-1", ""); !r2.Branch || r2.Commit != c1.Commit {
		t.Fatalf("resolve after commit = %+v", r2)
	}
	// Deleting the only file of a directory drops the directory.
	c2, err := m.CommitChanges(ctx, p, "agentflow/run-1", "", []Change{{Path: "docs/x.md", Deleted: true}, {Path: "nope/y", Deleted: true}}, "rm")
	if err != nil || !c2.Changed {
		t.Fatalf("delete: %+v %v", c2, err)
	}
	if files, _ := m.ListAt(1, c2.Commit, ""); !reflect.DeepEqual(files, []string{"README.md", "src/app/main.go"}) {
		t.Fatalf("after delete = %v", files)
	}
	// Same content again: no new commit.
	c3, _ := m.CommitChanges(ctx, p, "agentflow/run-1", "", []Change{{Path: "src/app/main.go", Content: []byte("package main\n")}}, "same")
	if c3.Changed || c3.Commit != c2.Commit {
		t.Fatalf("identical content made a commit: %+v", c3)
	}
	if _, err := m.CommitChanges(ctx, p, "agentflow/run-1", "", []Change{{Path: ".git/hooks/x", Content: []byte("x")}}, "bad"); err == nil {
		t.Fatal("wrote into .git")
	}
}

func TestResolveUsesRemoteBase(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 2, Name: "R", DefaultBranch: "main", Remote: Remote{URL: "file://" + newRemote(t, true)}}
	res, err := m.Resolve(ctx, p, "agentflow/run-7", "")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := m.ReadAt(2, res.Commit, "main.go"); err != nil || string(b) != "package main\n" {
		t.Fatalf("read = %q %v", b, err)
	}
	// A pinned commit wins while the branch does not exist.
	if r2, _ := m.Resolve(ctx, p, "agentflow/run-7", res.Commit); r2.Commit != res.Commit {
		t.Fatalf("pinned = %+v", r2)
	}
	// A remote that was never reachable is an error.
	bad := Project{ID: 3, Name: "B", DefaultBranch: "main", Remote: Remote{URL: "file:///nonexistent/repo.git"}}
	if _, err := m.Resolve(ctx, bad, "agentflow/run-8", ""); !errors.Is(err, ErrNeverFetched) {
		t.Fatalf("unreachable err = %v", err)
	}
}

// TestRunWorkspaceOverlay checks that a run's tools see their own pending
// writes on top of the pinned base, and that writes never touch git.
func TestRunWorkspaceOverlay(t *testing.T) {
	ctx := context.Background()
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	runID, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	run, _ := e.store.GetRun(ctx, runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	ws, err := e.rec.ForStep(ctx, run, steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if run2, _ := e.store.GetRun(ctx, runID); run2.RepoBase == "" {
		t.Fatal("base commit not pinned on the run")
	}
	if err := ws.Write(ctx, "src/new.go", "package src\n"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Delete(ctx, "README.md"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Delete(ctx, "missing.md"); !errors.Is(err, repotools.ErrNotFound) {
		t.Fatalf("delete missing err = %v", err)
	}
	if err := ws.Write(ctx, "../escape", "x"); err == nil {
		t.Fatal("wrote outside the repository")
	}
	files, _ := ws.List(ctx, "")
	if !reflect.DeepEqual(files, []string{"src/new.go"}) {
		t.Fatalf("files = %v", files)
	}
	if text, err := ws.Read(ctx, "src/new.go"); err != nil || text != "package src\n" {
		t.Fatalf("read pending = %q %v", text, err)
	}
	if _, err := ws.Read(ctx, "README.md"); !errors.Is(err, repotools.ErrNotFound) {
		t.Fatalf("deleted file still readable: %v", err)
	}
	pend, _ := e.store.PendingChanges(ctx, runID)
	if len(pend) != 2 {
		t.Fatalf("pending = %+v", pend)
	}
	if st, _ := e.rec.repos.Status(Project{ID: e.pid, DefaultBranch: "main"}); st.RunBranches != 0 {
		t.Fatal("a write created a run branch")
	}
}

func TestChatWorkspaceCommitsToChatBranch(t *testing.T) {
	ctx := context.Background()
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	ws, err := e.rec.ForChat(ctx, e.pid, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, "notes/plan.md", "# Plan\n"); err != nil {
		t.Fatal(err)
	}
	b, err := e.rec.repos.ReadFile(e.pid, ChatBranch(5), "notes/plan.md")
	if err != nil || string(b) != "# Plan\n" {
		t.Fatalf("chat branch file = %q %v", b, err)
	}
	if text, _ := ws.Read(ctx, "notes/plan.md"); text != "# Plan\n" {
		t.Fatalf("read back = %q", text)
	}
	// A new reply reads the chat branch.
	ws2, _ := e.rec.ForChat(ctx, e.pid, 5)
	if files, _ := ws2.List(ctx, "notes"); !reflect.DeepEqual(files, []string{"notes/plan.md"}) {
		t.Fatalf("files = %v", files)
	}
	if _, err := e.rec.repos.ReadFile(e.pid, "main", "notes/plan.md"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("chat write reached the default branch: %v", err)
	}
}

// TestCommitRun covers a commit step's commit (issue #19): pending changes go
// to the run branch on the pinned base and are marked committed; the
// end-of-run recording lands on top of them.
func TestCommitRun(t *testing.T) {
	ctx := context.Background()
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	runID, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	if msg, err := e.rec.CommitRun(ctx, runID, "nothing"); err != nil || !strings.Contains(msg, "Nothing to commit") {
		t.Fatalf("empty commit: %q %v", msg, err)
	}
	run, _ := e.store.GetRun(ctx, runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	ws, err := e.rec.ForStep(ctx, run, steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = ws.Write(ctx, "src/app.go", "package app\n")
	_ = ws.Delete(ctx, "README.md")
	summary, err := e.rec.CommitRun(ctx, runID, "Add the app")
	if err != nil || !strings.Contains(summary, "Committed 2 file change(s) to agentflow/run-") || !strings.Contains(summary, "delete `README.md`") {
		t.Fatalf("commit: %q %v", summary, err)
	}
	branch := RunBranch(runID)
	if b, err := e.rec.repos.ReadFile(e.pid, branch, "src/app.go"); err != nil || string(b) != "package app\n" {
		t.Fatalf("committed file: %q %v", b, err)
	}
	if _, err := e.rec.repos.ReadFile(e.pid, branch, "README.md"); err == nil {
		t.Fatal("deleted file still on the branch")
	}
	if pend, _ := e.store.PendingChanges(ctx, runID); len(pend) != 0 {
		t.Fatalf("still pending: %+v", pend)
	}
	if done, _ := e.store.CommittedChanges(ctx, runID); len(done) != 2 || done[0].CommitHash == "" {
		t.Fatalf("committed = %+v", done)
	}
	// Later reads see the branch.
	ws2, _ := e.rec.ForStep(ctx, run, steps[1].ID)
	if text, err := ws2.Read(ctx, "src/app.go"); err != nil || text != "package app\n" {
		t.Fatalf("read after commit: %q %v", text, err)
	}

	// The end-of-run recording goes on top of the committed changes.
	_, _, _ = e.store.ClaimNextRun(ctx)
	_ = e.store.StartRunStep(ctx, steps[0].ID, "p")
	_ = e.store.FinishRunStep(ctx, runID, steps[0].ID, store.StepResult{Status: store.StepSucceeded, Output: "done"})
	_ = e.store.FinishRun(ctx, runID, store.RunSucceeded, "", store.StepSkipped)
	if _, err := e.rec.SaveRun(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.rec.repos.ReadFile(e.pid, branch, "src/app.go"); err != nil {
		t.Fatalf("recording dropped the committed file: %v", err)
	}
	if _, err := e.rec.repos.ReadFile(e.pid, branch, RunDir(runID)+"/README.md"); err != nil {
		t.Fatalf("run summary missing: %v", err)
	}
}

// TestRunBaseStaysPinned checks that every step of a run reads the base the
// first one pinned, even when the caller passes a run loaded before the pin
// and the remote has moved on in between.
func TestRunBaseStaysPinned(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main", RepoURL: "file://" + remote})
	runID, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	stale, _ := e.store.GetRun(ctx, runID) // as the engine holds it for the whole pass
	steps, _ := e.store.ListRunSteps(ctx, runID)
	ws1, err := e.rec.ForStep(ctx, stale, steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	// The remote's main moves on.
	rrepo, err := git.PlainOpen(remote)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := rrepo.Reference("refs/heads/main", true)
	m := New(t.TempDir(), "Dev", "dev@example.com")
	blob, _ := writeBlob(rrepo, []byte("package moved\n"))
	tree, _ := writeTree(rrepo, []object.TreeEntry{{Name: "main.go", Mode: filemode.Regular, Hash: blob}})
	c, err := m.writeCommit(rrepo, tree, []plumbing.Hash{head.Hash()}, "move")
	if err != nil {
		t.Fatal(err)
	}
	if err := rrepo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", c)); err != nil {
		t.Fatal(err)
	}

	ws2, err := e.rec.ForStep(ctx, stale, steps[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := ws1.Read(ctx, "main.go")
	b, _ := ws2.Read(ctx, "main.go")
	if a != "package main\n" || b != a {
		t.Fatalf("step reads differ: %q vs %q", a, b)
	}
}

// TestWritesKeepModesAndRefuseUnsafeTargets checks that an executable stays
// executable and that a file write never replaces a directory or symlink or
// goes beneath a file.
func TestWritesKeepModesAndRefuseUnsafeTargets(t *testing.T) {
	ctx := context.Background()
	remote := filepath.Join(t.TempDir(), "remote.git")
	rrepo, err := git.PlainInit(remote, true)
	if err != nil {
		t.Fatal(err)
	}
	m := New(t.TempDir(), "Dev", "dev@example.com")
	script, _ := writeBlob(rrepo, []byte("#!/bin/sh\n"))
	inner, _ := writeBlob(rrepo, []byte("x"))
	srcTree, _ := writeTree(rrepo, []object.TreeEntry{{Name: "a.go", Mode: filemode.Regular, Hash: inner}})
	root, _ := writeTree(rrepo, []object.TreeEntry{
		{Name: "run.sh", Mode: filemode.Executable, Hash: script},
		{Name: "link", Mode: filemode.Symlink, Hash: inner},
		{Name: "src", Mode: filemode.Dir, Hash: srcTree},
	})
	c, _ := m.writeCommit(rrepo, root, nil, "init")
	_ = rrepo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", c))

	p := Project{ID: 1, Name: "S", DefaultBranch: "main", Remote: Remote{URL: "file://" + remote}}
	res, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"src", "link", "run.sh/x"} {
		if err := m.CheckWritable(1, res.Commit, bad); err == nil {
			t.Errorf("CheckWritable(%q) allowed", bad)
		}
		if _, err := m.CommitChanges(ctx, p, "agentflow/run-1", res.Commit, []Change{{Path: bad, Content: []byte("y")}}, "bad"); err == nil {
			t.Errorf("CommitChanges wrote %q", bad)
		}
	}
	for _, ok := range []string{"run.sh", "src/a.go", "src/new/b.go", "new.txt"} {
		if err := m.CheckWritable(1, res.Commit, ok); err != nil {
			t.Errorf("CheckWritable(%q) = %v", ok, err)
		}
	}
	out, err := m.CommitChanges(ctx, p, "agentflow/run-1", res.Commit, []Change{{Path: "run.sh", Content: []byte("#!/bin/sh\necho hi\n")}}, "edit")
	if err != nil {
		t.Fatal(err)
	}
	commit := commitOf(t, m.Path(1), "refs/heads/agentflow/run-1")
	if out.Commit != commit.Hash.String() {
		t.Fatal("branch tip mismatch")
	}
	tree, _ := commit.Tree()
	if e, err := tree.FindEntry("run.sh"); err != nil || e.Mode != filemode.Executable {
		t.Fatalf("run.sh mode = %v %v", e, err)
	}
}

func TestRunWorkspaceRefusesUnsafeWrites(t *testing.T) {
	ctx := context.Background()
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	runID, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	run, _ := e.store.GetRun(ctx, runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	ws, err := e.rec.ForStep(ctx, run, steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, "README.md/x", "y"); err == nil {
		t.Fatal("wrote beneath a committed file")
	}
	if err := ws.Write(ctx, "docs/a.md", "a"); err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, "docs", "y"); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("wrote over a pending directory: %v", err)
	}
	if err := ws.Write(ctx, "docs/a.md/b", "y"); err == nil {
		t.Fatal("wrote beneath a pending file")
	}
	if err := ws.Write(ctx, "docs/a.md", "a2"); err != nil {
		t.Fatalf("rewrite of a pending file: %v", err)
	}
	// The compiled compose files are Copperforge's (issue #143).
	for _, p := range []string{".copperforge/compose.yaml", "./.copperforge/compose.override.yaml", ".copperforge"} {
		if err := ws.Write(ctx, p, "x"); err == nil || !strings.Contains(err.Error(), "propose a template change") {
			t.Errorf("wrote %s: %v", p, err)
		}
		if err := ws.Delete(ctx, p); err == nil {
			t.Errorf("deleted %s", p)
		}
	}
}
