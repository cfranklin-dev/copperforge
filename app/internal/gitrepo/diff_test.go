package gitrepo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func render(lines []DiffLine) string {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text + "\n")
	}
	return b.String()
}

func TestUnified(t *testing.T) {
	old := "a\nb\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\n"
	new := "a\nB\nc\nd\ne\nf\ng\nh\ni\nj\nk\nl\nm\nn\nadded\n"
	lines, adds, dels, cut := Unified(old, new)
	want := `@@ -1,5 +1,5 @@
 a
-b
+B
 c
 d
 e
@@ -12,3 +12,4 @@
 l
 m
 n
+added
`
	if got := render(lines); got != want || adds != 2 || dels != 1 || cut {
		t.Fatalf("diff:\n%s\nadds %d dels %d", got, adds, dels)
	}
	if lines[0].Kind != "hunk" || lines[2].Kind != "del" || lines[3].Kind != "add" || lines[1].Kind != "ctx" {
		t.Fatalf("kinds %+v", lines[:4])
	}
	// New and deleted files.
	if got := render(must(Unified("", "x\ny\n"))); got != "@@ -0,0 +1,2 @@\n+x\n+y\n" {
		t.Fatalf("new file:\n%s", got)
	}
	if got := render(must(Unified("x\n", ""))); got != "@@ -1,1 +0,0 @@\n-x\n" {
		t.Fatalf("deleted file:\n%s", got)
	}
	if l, _, _, _ := Unified("same\n", "same\n"); len(l) != 0 {
		t.Fatalf("no-op diff %+v", l)
	}
	// Huge diffs are cut.
	big := strings.Repeat("line\n", MaxDiffLines+100)
	if l, a, _, cut := Unified("", big); !cut || len(l) != MaxDiffLines || a != MaxDiffLines+100 {
		t.Fatalf("cut %v len %d adds %d", cut, len(l), a)
	}
}

func must(l []DiffLine, _, _ int, _ bool) []DiffLine { return l }

// TestPendingDiffsAndDrop covers issue #93: pending changes diff against the
// run's base, a dropped change is left out of the commit, and later reads
// see the base version again.
func TestPendingDiffsAndDrop(t *testing.T) {
	ctx := context.Background()
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	runID, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	_, _, _ = e.store.ClaimNextRun(ctx)
	run, _ := e.store.GetRun(ctx, runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	ws, err := e.rec.ForStep(ctx, run, steps[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	readme, _ := ws.Read(ctx, "README.md")
	_ = ws.Write(ctx, "README.md", readme+"More text.\n")
	_ = ws.Write(ctx, "src/app.go", "package app\n")
	_ = ws.Write(ctx, "img.bin", "\x00\x01")

	diffs, err := e.rec.PendingDiffs(ctx, runID)
	if err != nil || len(diffs) != 3 {
		t.Fatalf("diffs %+v %v", diffs, err)
	}
	byPath := map[string]FileDiff{}
	for _, d := range diffs {
		byPath[d.Path] = d
	}
	if d := byPath["README.md"]; d.New || d.Adds != 1 || d.Dels != 0 || !strings.Contains(render(d.Lines), "+More text.") {
		t.Fatalf("README diff %+v", d)
	}
	if d := byPath["src/app.go"]; !d.New || d.Adds != 1 {
		t.Fatalf("new file diff %+v", d)
	}
	if d := byPath["img.bin"]; d.Note == "" || len(d.Lines) != 0 {
		t.Fatalf("binary diff %+v", d)
	}

	// A busy repository (a long fetch, say) is reported, never waited for.
	unlock := e.rec.repos.lock(e.pid)
	if _, err := e.rec.PendingDiffs(ctx, runID); !errors.Is(err, ErrBusy) {
		unlock()
		t.Fatalf("busy repository: %v", err)
	}
	unlock()

	// Dropping needs the run to wait for approval.
	if err := e.store.DropPendingChange(ctx, runID, "src/app.go"); !errors.Is(err, store.ErrInvalidState) {
		t.Fatalf("drop while running: %v", err)
	}
	if err := e.store.PauseForApproval(ctx, runID, steps[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := e.store.DropPendingChange(ctx, runID, "src/app.go"); err != nil {
		t.Fatal(err)
	}
	if err := e.store.DropPendingChange(ctx, runID, "src/app.go"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second drop: %v", err)
	}
	if dropped, _ := e.store.DroppedChanges(ctx, runID); len(dropped) != 1 || dropped[0] != "src/app.go" {
		t.Fatalf("dropped %v", dropped)
	}
	if _, err := ws.Read(ctx, "src/app.go"); err == nil {
		t.Fatal("dropped file still visible to the run's tools")
	}
	summary, err := e.rec.CommitRun(ctx, runID, "Partial")
	if err != nil || !strings.Contains(summary, "Committed 2 file change(s)") || strings.Contains(summary, "src/app.go") {
		t.Fatalf("commit: %q %v", summary, err)
	}
	if _, err := e.rec.repos.ReadFile(e.pid, RunBranch(runID), "src/app.go"); err == nil {
		t.Fatal("dropped change was committed")
	}
	if dropped, _ := e.store.DroppedChanges(ctx, runID); len(dropped) != 1 {
		t.Fatalf("dropped list after commit %v", dropped)
	}
	// Writing the path again makes it pending again.
	_ = ws.Write(ctx, "src/app.go", "package app // v2\n")
	if pend, _ := e.store.PendingChanges(ctx, runID); len(pend) != 1 || pend[0].Path != "src/app.go" {
		t.Fatalf("pending after rewrite %+v", pend)
	}
	if dropped, _ := e.store.DroppedChanges(ctx, runID); len(dropped) != 0 {
		t.Fatalf("rewritten path still listed as dropped %v", dropped)
	}
	// The diff of a later change is against the run branch now.
	diffs, _ = e.rec.PendingDiffs(ctx, runID)
	if len(diffs) != 1 || !diffs[0].New {
		t.Fatalf("diff against run branch %+v", diffs)
	}
}
