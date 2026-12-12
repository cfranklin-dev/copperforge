package gitrepo

import (
	"context"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// docsRemote creates a bare remote whose HEAD points at "trunk" and which
// also has a "main" branch.
func docsRemote(t *testing.T) string {
	t.Helper()
	dir := newRemote(t, true) // main: main.go
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := New(t.TempDir(), "Dev", "dev@example.com")
	var entries []object.TreeEntry
	for name, body := range map[string]string{
		"Readme.md": "# Shop\n\n[![CI](badge.svg)](ci)\n\nShop is an online store\nwritten in Go.\n\n## Build\n\nmake\n",
		"AGENTS.md": "Run `make test` before committing.\n",
		"logo.png":  "\x89PNG\x00\x01",
		"main.go":   "package main\n",
	} {
		h, _ := writeBlob(repo, []byte(body))
		entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: h})
	}
	tree, _ := writeTree(repo, entries)
	c, err := m.writeCommit(repo, tree, nil, "docs")
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/trunk", c)); err != nil {
		t.Fatal(err)
	}
	if err := setHead(repo, "trunk"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestImportReadsRemote(t *testing.T) {
	remote := docsRemote(t)
	m := New(t.TempDir(), "Copperforge", "af@example.com")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: "file://" + remote}}

	imp, _, err := m.Import(context.Background(), p, false)
	if err != nil {
		t.Fatal(err)
	}
	if imp.DefaultBranch != "trunk" || imp.Commit == "" || imp.Empty {
		t.Fatalf("import = %+v", imp)
	}
	if strings.Join(imp.Files, ",") != "AGENTS.md,Readme.md" {
		t.Fatalf("files = %v", imp.Files)
	}
	if imp.Description != "Shop is an online store written in Go." {
		t.Fatalf("description = %q", imp.Description)
	}
	for _, want := range []string{"## AGENTS.md", "make test", "## Readme.md", "branch trunk"} {
		if !strings.Contains(imp.Context, want) {
			t.Errorf("context missing %q:\n%s", want, imp.Context)
		}
	}
	if strings.Contains(imp.Context, "PNG") {
		t.Error("binary file read")
	}
	// The fetched branch is now the base for run branches.
	p.DefaultBranch = imp.DefaultBranch
	if st, _ := m.Status(p); st.BaseRef != "origin/trunk" {
		t.Fatalf("base = %q", st.BaseRef)
	}

	// Re-import keeps a branch the user chose when the remote has it.
	p.DefaultBranch = "main"
	if imp, _, err = m.Import(context.Background(), p, true); err != nil || imp.DefaultBranch != "main" || len(imp.Files) != 0 {
		t.Fatalf("keep branch: %+v %v", imp, err)
	}
	// ...but not one the remote lacks.
	p.DefaultBranch = "gone"
	if imp, _, err = m.Import(context.Background(), p, true); err != nil || imp.DefaultBranch != "trunk" {
		t.Fatalf("missing branch: %+v %v", imp, err)
	}
}

func TestImportEmptyAndUnreachable(t *testing.T) {
	m := New(t.TempDir(), "Copperforge", "af@example.com")
	imp, _, err := m.Import(context.Background(), Project{ID: 1, Name: "E", DefaultBranch: "main", Remote: Remote{URL: "file://" + newRemote(t, false)}}, false)
	if err != nil || !imp.Empty || imp.DefaultBranch != "main" {
		t.Fatalf("empty: %+v %v", imp, err)
	}
	if _, _, err := m.Import(context.Background(), Project{ID: 2, Name: "X", DefaultBranch: "main", Remote: Remote{URL: "file:///does/not/exist.git"}}, false); err == nil {
		t.Fatal("unreachable remote imported")
	}
	if _, _, err := m.Import(context.Background(), Project{ID: 3, Name: "L", DefaultBranch: "main"}, false); err == nil {
		t.Fatal("project without URL imported")
	}
}

func TestDescribe(t *testing.T) {
	cases := map[string]string{
		"Title\n=====\n\nA tool.\n":                   "A tool.",
		"# T\n\n```\ncode\n```\n\nReal text here.\n":  "Real text here.",
		"<p align=center><img></p>\n\nHello\nworld\n": "Hello world",
		"# Only a heading\n":                          "",
		"Title\n-----\nSub text\n\nmore\n":            "Sub text",
		strings.Repeat("word ", 100):                  strings.TrimSpace(strings.Repeat("word ", 60)) + "…",
	}
	for in, want := range cases {
		if got := describe(in); got != want {
			t.Errorf("describe(%q) = %q, want %q", in, got, want)
		}
	}
}
