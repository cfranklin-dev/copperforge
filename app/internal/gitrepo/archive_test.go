package gitrepo

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func readZip(t *testing.T, data []byte) map[string]*zip.File {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*zip.File{}
	for _, f := range zr.File {
		out[f.Name] = f
	}
	return out
}

func zipText(t *testing.T, f *zip.File) string {
	t.Helper()
	r, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestArchiveLocalProject(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}

	if _, err := m.Archive(ctx, p, "", "shop"); !errors.Is(err, ErrNothingToDownload) {
		t.Fatalf("no repository yet: %v", err)
	}
	if _, err := m.Save(ctx, p, runCommit(7)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Archive(ctx, p, "main", "shop"); err == nil {
		t.Fatal("non-Copperforge branch names must be rejected")
	}
	if _, err := m.Archive(ctx, p, RunBranch(8), "shop"); !errors.Is(err, ErrNothingToDownload) {
		t.Fatalf("missing branch: %v", err)
	}

	base, err := m.Archive(ctx, p, "", "shop")
	if err != nil {
		t.Fatal(err)
	}
	files := readZip(t, base.Data)
	if base.Ref != "main" || len(base.Commit) != 40 || len(files) != 1 || files["shop/README.md"] == nil {
		t.Fatalf("base archive %s %s %v", base.Ref, base.Commit, files)
	}

	run, err := m.Archive(ctx, p, RunBranch(7), "shop-run-7/")
	if err != nil {
		t.Fatal(err)
	}
	files = readZip(t, run.Data)
	if run.Ref != "agentflow/run-7" || len(files) != 3 {
		t.Fatalf("run archive %s %v", run.Ref, files)
	}
	if got := zipText(t, files["shop-run-7/.agentflow/runs/7/01-plan.md"]); got != "the plan" {
		t.Fatalf("plan content %q", got)
	}

	unlock := m.lock(1)
	_, err = m.Archive(ctx, p, "", "shop")
	unlock()
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("busy repository: %v", err)
	}
}

func TestArchiveKeepsModesAndSkipsSubmodules(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "remote.git")
	repo, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	m := New(t.TempDir(), "Dev", "dev@example.com")
	script, _ := writeBlob(repo, []byte("#!/bin/sh\necho hi\n"))
	code, _ := writeBlob(repo, []byte("package main\n"))
	link, _ := writeBlob(repo, []byte("cmd/main.go"))
	sub, _ := writeTree(repo, []object.TreeEntry{{Name: "main.go", Mode: filemode.Regular, Hash: code}})
	tree, _ := writeTree(repo, []object.TreeEntry{
		{Name: "build.sh", Mode: filemode.Executable, Hash: script},
		{Name: "cmd", Mode: filemode.Dir, Hash: sub},
		{Name: "main.go", Mode: filemode.Symlink, Hash: link},
		{Name: "vendor", Mode: filemode.Submodule, Hash: plumbing.NewHash("0123456789012345678901234567890123456789")},
	})
	c, err := m.writeCommit(repo, tree, nil, "initial")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", c)); err != nil {
		t.Fatal(err)
	}

	p := Project{ID: 2, Name: "Tool", DefaultBranch: "main", Remote: Remote{URL: "file://" + dir}}
	if _, err := m.Archive(ctx, p, "", "tool"); !errors.Is(err, ErrNothingToDownload) {
		t.Fatalf("never fetched: %v", err)
	}
	if _, _, _, err := m.Check(ctx, p); err != nil {
		t.Fatal(err)
	}
	a, err := m.Archive(ctx, p, "", "tool")
	if err != nil {
		t.Fatal(err)
	}
	if a.Ref != "origin/main" || a.Commit != c.String() {
		t.Fatalf("archive of %s at %s, want origin/main at %s", a.Ref, a.Commit, c)
	}
	files := readZip(t, a.Data)
	if len(files) != 3 || files["tool/vendor"] != nil {
		t.Fatalf("files %v", files)
	}
	if f := files["tool/build.sh"]; f == nil || f.Mode().Perm() != 0o755 {
		t.Fatalf("build.sh should be executable: %v", f)
	}
	if f := files["tool/cmd/main.go"]; f == nil || f.Mode().Perm() != 0o644 || zipText(t, f) != "package main\n" {
		t.Fatalf("cmd/main.go %v", f)
	}
	if f := files["tool/main.go"]; f == nil || f.Mode()&fs.ModeSymlink == 0 || zipText(t, f) != "cmd/main.go" {
		t.Fatalf("main.go should be a symlink: %v", f)
	}
}
