package gitrepo

import (
	"context"
	"errors"
	"testing"
)

// TestDevServerReads covers the dev server's git reads (issue #71):
// commits found by full or abbreviated ID, the followed tip, the recent
// commit list, and files, directories and missing paths at a commit.
func TestDevServerReads(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "Dev", "dev@example.com")
	p := Project{ID: 1, Name: "Site", DefaultBranch: "main"}

	if tip, err := m.DevTip(p); err != nil || tip != "" {
		t.Fatalf("tip before the repository exists: %q %v", tip, err)
	}
	if _, err := m.FindCommit(1, "abcd"); !errors.Is(err, ErrCommitNotFound) {
		t.Fatalf("find before the repository exists: %v", err)
	}
	base, err := m.Resolve(ctx, p, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	first, err := m.CommitChanges(ctx, p, "agentflow/run-1", base.Commit, []Change{
		{Path: "site/index.html", Content: []byte("<h1>v1</h1>")},
		{Path: "site/docs/index.html", Content: []byte("docs")},
	}, "first version")
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.CommitChanges(ctx, p, "agentflow/run-1", "", []Change{{Path: "site/index.html", Content: []byte("<h1>v2</h1>")}}, "second version")
	if err != nil {
		t.Fatal(err)
	}

	if tip, _ := m.DevTip(p); tip != base.Commit {
		t.Fatalf("tip = %q, want main %q", tip, base.Commit)
	}
	for _, id := range []string{first.Commit, first.Commit[:7], "  " + first.Commit[:12] + " "} {
		if got, err := m.FindCommit(1, id); err != nil || got != first.Commit {
			t.Errorf("FindCommit(%q) = %q, %v", id, got, err)
		}
	}
	if _, err := m.FindCommit(1, "xyz!"); !errors.Is(err, ErrNotCommitID) {
		t.Errorf("non-hex ID: %v", err)
	}
	if _, err := m.FindCommit(1, "abc"); !errors.Is(err, ErrNotCommitID) {
		t.Errorf("3-character ID: %v", err)
	}
	missing := "0000000000000000000000000000000000000000"
	if second.Commit == missing || first.Commit == missing {
		t.Skip("improbable hash")
	}
	if _, err := m.FindCommit(1, missing); !errors.Is(err, ErrCommitNotFound) {
		t.Errorf("unknown full ID: %v", err)
	}

	list, err := m.RecentCommits(p, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].Hash != second.Commit || list[0].Subject != "second version" ||
		len(list[0].Refs) != 1 || list[0].Refs[0] != "agentflow/run-1" || list[2].Hash != base.Commit || list[2].Refs[0] != "main" {
		t.Fatalf("recent commits: %+v", list)
	}
	if list, _ := m.RecentCommits(p, 1); len(list) != 1 {
		t.Fatalf("limit ignored: %d", len(list))
	}

	if kind, body, err := m.ReadSite(1, first.Commit, "site/index.html"); err != nil || kind != SiteFile || string(body) != "<h1>v1</h1>" {
		t.Errorf("v1 index: %v %q %v", kind, body, err)
	}
	if kind, body, _ := m.ReadSite(1, second.Commit, "site/index.html"); kind != SiteFile || string(body) != "<h1>v2</h1>" {
		t.Errorf("v2 index: %v %q", kind, body)
	}
	if kind, _, _ := m.ReadSite(1, second.Commit, "site/docs"); kind != SiteDir {
		t.Errorf("directory: %v", kind)
	}
	if kind, _, _ := m.ReadSite(1, second.Commit, "site/nope.html"); kind != SiteMissing {
		t.Errorf("missing file: %v", kind)
	}
	if kind, _, err := m.ReadSite(1, missing, "site/index.html"); kind != SiteMissing || err != nil {
		t.Errorf("vanished commit: %v %v", kind, err)
	}
}
