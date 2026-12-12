package gitrepo

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
)

// TestBrowse covers the file browser (issue #172): directories first, text
// shown, binary files only downloadable, missing and invalid paths not
// found, and a repository in use reported as busy instead of waited for.
func TestBrowse(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	if v, err := m.Browse(1, "main", ""); err != nil || v.Commit != "" {
		t.Fatalf("no repository: %+v %v", v, err)
	}
	if _, err := m.CommitDefault(ctx, p, []Change{{Path: "a.txt", Content: []byte("hello\n")}, {Path: "src/deep/b.bin", Content: []byte{0, 1, 2}}}, "files"); err != nil {
		t.Fatal(err)
	}
	v, err := m.Browse(1, "main", "")
	if err != nil || len(v.Entries) != 3 || !v.Entries[0].Dir || v.Entries[0].Name != "src" || v.Subject != "files" {
		t.Fatalf("root: %+v %v", v, err)
	}
	if v, err = m.Browse(1, "main", "src/"); err != nil || len(v.Entries) != 1 || v.Entries[0].Path != "src/deep" || v.Dir() != "src" {
		t.Fatalf("src: %+v %v", v, err)
	}
	if v, err = m.Browse(1, "main", "a.txt"); err != nil || !v.Shown || v.Text != "hello\n" || v.Dir() != "" {
		t.Fatalf("a.txt: %+v %v", v, err)
	}
	if v, err = m.Browse(1, "main", "src/deep/b.bin"); err != nil || v.Shown || !v.IsFile || v.Size != 3 || v.Dir() != "src/deep" {
		t.Fatalf("b.bin: %+v %v", v, err)
	}
	for _, bad := range []string{"nope", "a.txt/x", "../x", "src/../../x", ".git/config"} {
		if _, err := m.Browse(1, "main", bad); !errors.Is(err, ErrFileNotFound) {
			t.Errorf("%q: %v", bad, err)
		}
		if _, _, err := m.OpenFile(1, "main", bad); !errors.Is(err, ErrFileNotFound) {
			t.Errorf("open %q: %v", bad, err)
		}
	}
	if _, _, err := m.OpenFile(1, "main", "src"); !errors.Is(err, ErrFileNotFound) {
		t.Errorf("open a directory: %v", err)
	}
	r, size, err := m.OpenFile(1, "main", "src/deep/b.bin")
	if err != nil || size != 3 {
		t.Fatal(size, err)
	}
	if b, _ := io.ReadAll(r); string(b) != "\x00\x01\x02" {
		t.Fatalf("content %q", b)
	}
	r.Close()
	unlock := m.lock(1)
	defer unlock()
	if _, err := m.Browse(1, "main", ""); !errors.Is(err, ErrBusy) {
		t.Fatalf("busy: %v", err)
	}
}

func TestUploadPath(t *testing.T) {
	if p, err := UploadPath("/docs/img/", "a b.png"); err != nil || p != "docs/img/a b.png" {
		t.Fatal(p, err)
	}
	for _, c := range [][2]string{{"", "../x"}, {"..", "x"}, {"", ".git"}, {".git/hooks", "x"}, {".agentflow/runs", "x"}, {"", ".agentflow"}, {"", `a\b`}, {"", " "}, {"", ".."}, {"a\nb", "x"}} {
		if p, err := UploadPath(c[0], c[1]); err == nil {
			t.Errorf("%q accepted as %q", c, p)
		}
	}
}

// TestCommitProd covers uploads to prod (issue #172): refused before the
// first promotion without creating anything, then a commit on prod only,
// pushed when allowed, after which dev still promotes.
func TestCommitProd(t *testing.T) {
	ctx := context.Background()
	up := func(content string) []Change { return []Change{{Path: "hot.txt", Content: []byte(content)}} }

	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	if _, err := m.CommitProd(ctx, p, "prod", up("x"), "up", true); !errors.Is(err, ErrNoProdBranch) || m.HasBranch(1, "prod") {
		t.Fatalf("missing prod: %v", err)
	}
	if _, err := m.CommitProd(ctx, p, "main", up("x"), "up", true); err == nil {
		t.Fatal("the dev branch was accepted as prod")
	}
	if _, err := m.CommitDefault(ctx, p, []Change{{Path: "a.txt", Content: []byte("a")}}, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Promote(ctx, p, "prod", false); err != nil {
		t.Fatal(err)
	}
	main := readRef(t, m, p, "refs/heads/main")
	res, err := m.CommitProd(ctx, p, "prod", up("x"), "up", true)
	if err != nil || !res.Changed || res.Pushed || res.Target != "prod" || res.Commit != readRef(t, m, p, "refs/heads/prod") {
		t.Fatalf("upload: %+v %v", res, err)
	}
	if readRef(t, m, p, "refs/heads/main") != main {
		t.Fatal("an upload to prod moved main")
	}
	if again, err := m.CommitProd(ctx, p, "prod", up("x"), "up", true); err != nil || again.Changed {
		t.Fatalf("unchanged: %+v %v", again, err)
	}
	if _, err := m.CommitProd(ctx, p, "prod", []Change{{Path: "a.txt/b", Content: []byte("x")}}, "up", true); err == nil || !strings.Contains(err.Error(), "is a file") {
		t.Fatalf("below a file: %v", err)
	}
	if _, err := m.CommitDefault(ctx, p, []Change{{Path: "b.txt", Content: []byte("b")}}, "b"); err != nil {
		t.Fatal(err)
	}
	if pr, err := m.Promote(ctx, p, "prod", false); err != nil || pr.FastForward {
		t.Fatalf("promote after upload: %+v %v", pr, err)
	}
	if readAt(t, m, p, "prod", "hot.txt") != "x" || readAt(t, m, p, "prod", "b.txt") != "b" {
		t.Fatal("prod lost a side")
	}

	// With a remote: pushed only when the project allows it.
	remote := newRemote(t, true)
	p = Project{ID: 2, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	if _, err := m.CommitProd(ctx, p, "prod", up("x"), "up", true); !errors.Is(err, ErrNoProdBranch) {
		t.Fatalf("remote without prod: %v", err)
	}
	if _, err := m.Promote(ctx, p, "prod", true); err != nil {
		t.Fatal(err)
	}
	res, err = m.CommitProd(ctx, p, "prod", up("x"), "up", true)
	if err != nil || !res.Pushed || res.Warning != "" || commitOf(t, remote, "refs/heads/prod").Hash.String() != res.Commit {
		t.Fatalf("pushed upload: %+v %v", res, err)
	}
	p.AllowPush = false
	if res, err = m.CommitProd(ctx, p, "prod", up("y"), "up", true); err != nil || !res.Changed || res.Pushed || commitOf(t, remote, "refs/heads/prod").Hash.String() == res.Commit {
		t.Fatalf("upload without push permission: %+v %v", res, err)
	}

	// A remote that was never reached: nothing is committed to a history
	// the next fetch would drop.
	p = Project{ID: 3, Name: "Shop", DefaultBranch: "main", Remote: Remote{URL: t.TempDir() + "/missing"}}
	if res, err := m.CommitDefault(ctx, p, up("x"), "up"); err == nil {
		t.Fatalf("unreachable remote: %+v", res)
	}
	if repo, err := git.PlainOpen(m.Path(3)); err == nil {
		if _, err := repo.Reference("refs/heads/main", true); err == nil {
			t.Fatal("main was created")
		}
	}
}
