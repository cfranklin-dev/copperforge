package gitrepo

import (
	"context"
	"testing"
)

// TestReachable covers issue #120's change status: a commit on an
// unmerged run branch reaches nothing, a merged one is in dev, and after a
// promotion it is in prod too; with no prod branch ProdExists is false.
func TestReachable(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	if rc, err := m.Reachable(p, "prod", []string{"0123456789012345678901234567890123456789"}); err != nil || len(rc.Dev) != 0 {
		t.Fatalf("no repository: %+v %v", rc, err)
	}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	c1 := branchOn(t, m, p, "agentflow/run-1", start.Commit, Change{Path: "a.txt", Content: []byte("a\n")})
	c2 := branchOn(t, m, p, "agentflow/run-2", start.Commit, Change{Path: "b.txt", Content: []byte("b\n")})
	rc, err := m.Reachable(p, "prod", []string{c1, c2})
	if err != nil || rc.Dev[c1] || rc.Dev[c2] || rc.ProdExists {
		t.Fatalf("before merge: %+v %v", rc, err)
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	if rc, _ = m.Reachable(p, "prod", []string{c1, c2}); !rc.Dev[c1] || rc.Dev[c2] || rc.ProdExists {
		t.Fatalf("after merge: %+v", rc)
	}
	if _, err := m.Promote(ctx, p, "prod", false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, p, "agentflow/run-2", ""); err != nil {
		t.Fatal(err)
	}
	rc, _ = m.Reachable(p, "prod", []string{c1, c2})
	if !rc.ProdExists || !rc.Prod[c1] || rc.Prod[c2] || !rc.Dev[c1] || !rc.Dev[c2] {
		t.Fatalf("after promotion: %+v", rc)
	}
	// A busy repository is reported, not waited for.
	unlock, _ := m.tryLock(p.ID)
	if _, err := m.Reachable(p, "prod", []string{c1}); err != ErrBusy {
		t.Fatalf("busy: %v", err)
	}
	unlock()
}

// TestReachableMergeSecondParent: a run commit merged after the default
// branch moved on is the merge's second parent; it is found within a few
// steps however long the first-parent history behind it is.
func TestReachableMergeSecondParent(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	start, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	tip := start.Commit
	grow := func(n int, prefix string) {
		for i := range n {
			tip = branchOn(t, m, p, "agentflow/run-x", tip, Change{Path: prefix + itoaTest(i) + ".txt", Content: []byte("x\n")})
		}
		setRef(t, m, p, "refs/heads/main", tip)
	}
	grow(30, "old")
	run := branchOn(t, m, p, "agentflow/run-2", tip, Change{Path: "feature.txt", Content: []byte("f\n")})
	grow(5, "new")
	res, err := m.MergeBranch(ctx, p, "agentflow/run-2", "")
	if err != nil || res.FastForward {
		t.Fatalf("merge: %+v %v", res, err)
	}
	old := maxReachWalk
	maxReachWalk = 10
	defer func() { maxReachWalk = old }()
	if rc, err := m.Reachable(p, "prod", []string{run}); err != nil || !rc.Dev[run] {
		t.Fatalf("second parent not found: %+v %v", rc, err)
	}
}

func itoaTest(i int) string { return string(rune('a'+i/26)) + string(rune('a'+i%26)) }
