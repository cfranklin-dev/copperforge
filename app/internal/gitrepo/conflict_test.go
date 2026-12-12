package gitrepo

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestConflictResolution checks issue #102: two branches from the same base
// change the same files (like runs 13 and 14 of a project whose merges are
// not pushed yet); after the first merges, the second's conflict is
// reported with each side's diff, PrepareResolution writes a merge commit
// with markers in the conflicting files and the branch's other changes, a
// resolver branch on top of it merges as a fast-forward once the markers
// are gone, and a merge that still holds markers is refused.
func TestConflictResolution(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-13", "")
	if err != nil {
		t.Fatal(err)
	}
	base := branchOn(t, m, p, "agentflow/run-12", start.Commit, Change{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<p>Shipping</p>\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-12", ""); err != nil {
		t.Fatal(err)
	}
	branchOn(t, m, p, "agentflow/run-13", base, Change{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<p>Shipping</p>\n<p>Privacy</p>\n")})
	branchOn(t, m, p, "agentflow/run-14", base,
		Change{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n")},
		Change{Path: "main.py", Content: []byte("print('no shipping')\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-13", "merge 13"); err != nil {
		t.Fatal(err)
	}
	var ce *ConflictError
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-14", ""); !errors.As(err, &ce) {
		t.Fatalf("run-14 merge: %v", err)
	}

	if _, err := m.Conflicts(p, "agentflow/run-13"); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("merged branch: %v", err)
	}
	rep, err := m.Conflicts(p, "agentflow/run-14")
	if err != nil || len(rep.Files) != 1 || rep.Files[0].Path != "policies.html" || rep.Base != base || len(rep.TargetLog) == 0 {
		t.Fatalf("report: %+v %v", rep, err)
	}
	f := rep.Files[0]
	if f.Target.Adds != 1 || f.Branch.Dels != 1 || f.Target.Deleted || f.Branch.Deleted {
		t.Fatalf("side diffs: %+v", f)
	}

	res, err := m.PrepareResolution(ctx, p, "agentflow/run-14")
	if err != nil || len(res.Paths) != 1 {
		t.Fatalf("prepare: %+v %v", res, err)
	}
	mc := commitOf(t, m.Path(1), "refs/heads/main")
	prepared, _ := m.ReadAt(1, res.Commit, "policies.html")
	for _, want := range []string{"<<<<<<< main\n", "<p>Privacy</p>", "||||||| merge base\n", "=======\n", ">>>>>>> agentflow/run-14\n"} {
		if !strings.Contains(string(prepared), want) {
			t.Fatalf("prepared file lacks %q:\n%s", want, prepared)
		}
	}
	if py, _ := m.ReadAt(1, res.Commit, "main.py"); string(py) != "print('no shipping')\n" {
		t.Fatalf("non-conflicting change missing: %q", py)
	}
	if mc.Hash.String() == res.Commit {
		t.Fatal("PrepareResolution moved main")
	}

	// A resolver that leaves the markers: the merge is refused.
	if _, err := m.CommitChanges(ctx, p, "agentflow/run-15", res.Commit, []Change{{Path: "notes.txt", Content: []byte("x\n")}}, "half"); err != nil {
		t.Fatal(err)
	}
	var me *MarkerError
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-15", ""); !errors.As(err, &me) || me.Paths[0] != "policies.html" {
		t.Fatalf("markers merged: %v", err)
	}
	if commitOf(t, m.Path(1), "refs/heads/main").Hash != mc.Hash {
		t.Fatal("refused merge moved main")
	}

	// A resolver that fixes the file: fast-forward, and run-14 is merged.
	if _, err := m.CommitChanges(ctx, p, "agentflow/run-16", res.Commit,
		[]Change{{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<p>Privacy</p>\n")}}, "resolve"); err != nil {
		t.Fatal(err)
	}
	r, err := m.MergeBranch(ctx, p, "agentflow/run-16", "")
	if err != nil || !r.FastForward {
		t.Fatalf("resolved merge: %+v %v", r, err)
	}
	if readAt(t, m, p, "main", "policies.html") != "<h1>Policies</h1>\n<p>Privacy</p>\n" || readAt(t, m, p, "main", "main.py") == "" {
		t.Fatal("main after resolution")
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-14", ""); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("run-14 after resolution: %v", err)
	}
	if _, err := m.PrepareResolution(ctx, p, "agentflow/run-14"); !errors.Is(err, ErrAlreadyMerged) {
		t.Fatalf("prepare merged: %v", err)
	}

	// A clean branch has nothing to resolve.
	branchOn(t, m, p, "agentflow/run-17", r.Commit, Change{Path: "c.txt", Content: []byte("c\n")})
	if _, err := m.Conflicts(p, "agentflow/run-17"); !errors.Is(err, ErrNoConflict) {
		t.Fatalf("clean conflicts: %v", err)
	}
	if _, err := m.PrepareResolution(ctx, p, "agentflow/run-17"); !errors.Is(err, ErrNoConflict) {
		t.Fatalf("clean prepare: %v", err)
	}
	if !hasMarkers([]byte("a\n<<<<<<< x\nb\n=======\nc\n>>>>>>> y\n")) || hasMarkers([]byte("<<<<<<< only a start\n")) {
		t.Fatal("hasMarkers")
	}
}

// TestConflictResolutionRemote reproduces run 14 of issue #102 on a project
// with a remote: two runs start from origin/main, the first is merged
// locally but not pushed, the second conflicts. The resolution is prepared
// on the local main, a resolver branch from it merges as a fast-forward,
// and pushing sends one fast-forward to the remote. Hunks changed on one
// side only are merged line by line; a file whose hunks do not overlap
// needs no resolver at all (AdoptResolution).
func TestConflictResolutionRemote(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	m := New(t.TempDir(), "", "")
	p := Project{ID: 7, Name: "Glass", DefaultBranch: "main", Remote: Remote{URL: remote}, AllowPush: true}
	start, err := m.Resolve(ctx, p, "agentflow/run-13", "")
	if err != nil {
		t.Fatal(err)
	}
	origin := commitOf(t, remote, "refs/heads/main")
	if start.Commit != origin.Hash.String() {
		t.Fatalf("run base %s is not origin/main %s", start.Commit, origin.Hash)
	}
	page := "<h1>Policies</h1>\n<p>Shipping</p>\n<p>Returns</p>\n<footer>x</footer>\n"
	notes := "one\ntwo\nthree\nfour\nfive\nsix\nseven\n"
	base := branchOn(t, m, p, "agentflow/run-12", start.Commit,
		Change{Path: "policies.html", Content: []byte(page)}, Change{Path: "notes.txt", Content: []byte(notes)})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-12", ""); err != nil {
		t.Fatal(err)
	}
	// Run 13 adds a privacy section and edits the top of notes.txt; run 14,
	// from the same base, removes shipping and returns and edits its end.
	branchOn(t, m, p, "agentflow/run-13", base,
		Change{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<p>Shipping</p>\n<p>Returns</p>\n<p>Privacy</p>\n<footer>x</footer>\n")},
		Change{Path: "notes.txt", Content: []byte("ONE\ntwo\nthree\nfour\nfive\nsix\nseven\n")})
	branchOn(t, m, p, "agentflow/run-14", base,
		Change{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<footer>x</footer>\n")},
		Change{Path: "notes.txt", Content: []byte("one\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-13", ""); err != nil {
		t.Fatal(err)
	}
	if commitOf(t, remote, "refs/heads/main").Hash != origin.Hash {
		t.Fatal("merge pushed")
	}
	var ce *ConflictError
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-14", ""); !errors.As(err, &ce) || len(ce.Paths) != 2 {
		t.Fatalf("run-14 merge: %v", err)
	}

	res, err := m.PrepareResolution(ctx, p, "agentflow/run-14")
	if err != nil || len(res.Paths) != 1 || res.Paths[0] != "policies.html" || len(res.AutoMerged) != 1 || res.AutoMerged[0] != "notes.txt" {
		t.Fatalf("prepare: %+v %v", res, err)
	}
	notesOut, _ := m.ReadAt(7, res.Commit, "notes.txt")
	if string(notesOut) != "ONE\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n" {
		t.Fatalf("notes merged line by line: %q", notesOut)
	}
	pol, _ := m.ReadAt(7, res.Commit, "policies.html")
	if s := string(pol); !strings.HasPrefix(s, "<h1>Policies</h1>\n<<<<<<< main\n") || !strings.HasSuffix(s, ">>>>>>> agentflow/run-14\n<footer>x</footer>\n") {
		t.Fatalf("markers should surround only the changed hunk:\n%s", pol)
	}

	if _, err := m.CommitChanges(ctx, p, "agentflow/run-15", res.Commit,
		[]Change{{Path: "policies.html", Content: []byte("<h1>Policies</h1>\n<p>Privacy</p>\n<footer>x</footer>\n")}}, "fix: resolve"); err != nil {
		t.Fatal(err)
	}
	r, err := m.MergeBranch(ctx, p, "agentflow/run-15", "")
	if err != nil || !r.FastForward {
		t.Fatalf("resolver merge: %+v %v", r, err)
	}
	pr, err := m.PushDefault(ctx, p)
	if err != nil || !pr.Pushed {
		t.Fatalf("push: %+v %v", pr, err)
	}
	final := commitOf(t, remote, "refs/heads/main")
	if final.Hash.String() != r.Commit {
		t.Fatalf("remote main %s, want %s", final.Hash, r.Commit)
	}
	if ok, err := origin.IsAncestor(final); err != nil || !ok {
		t.Fatal("push was not a fast-forward")
	}

	// Non-overlapping hunks only: nothing for a resolver to do.
	cur := r.Commit
	branchOn(t, m, p, "agentflow/run-20", cur, Change{Path: "notes.txt", Content: []byte("1\ntwo\nthree\nfour\nfive\nsix\nSEVEN\n")})
	branchOn(t, m, p, "agentflow/run-21", cur, Change{Path: "notes.txt", Content: []byte("ONE\ntwo\nthree\nfour\nfive\nsix\n7\n")})
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-20", ""); err != nil {
		t.Fatal(err)
	}
	clean, err := m.PrepareResolution(ctx, p, "agentflow/run-21")
	if err != nil || len(clean.Paths) != 0 || len(clean.AutoMerged) != 1 {
		t.Fatalf("clean prepare: %+v %v", clean, err)
	}
	if err := m.AdoptResolution(p, "agentflow/merge-run-21", clean.Commit); err != nil {
		t.Fatal(err)
	}
	if r, err := m.MergeBranch(ctx, p, "agentflow/merge-run-21", ""); err != nil || !r.FastForward {
		t.Fatalf("adopted merge: %+v %v", r, err)
	}
	if got := readAt(t, m, p, "main", "notes.txt"); got != "1\ntwo\nthree\nfour\nfive\nsix\n7\n" {
		t.Fatalf("notes after adoption: %q", got)
	}
	if err := m.AdoptResolution(p, "agentflow/merge-run-21", clean.Commit); err == nil {
		t.Fatal("adopted onto an existing branch")
	}
}
