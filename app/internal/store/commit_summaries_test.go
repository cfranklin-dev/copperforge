package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestCommitSummaries checks issue #107: summaries are cached per project
// and commit, every attempt's tokens add up, a failure never replaces a
// success, usage reaches the Cost tab and the balance tracker, and rows go
// with their project.
func TestCommitSummaries(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	other, _ := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})
	const sha = "0123456789abcdef0123456789abcdef01234567"
	use := func(in, out int64) ModelUsage {
		return ModelUsage{Model: "claude-haiku-5-5", Input: in, CacheRead: 1, CacheWrite: 2, Output: out}
	}

	if _, err := s.GetCommitSummary(ctx, pid, sha); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	// A failed attempt: no summary, but its tokens count.
	if err := s.RecordCommitSummary(ctx, CommitSummary{ProjectID: pid, Commit: sha, Error: "cut off", ModelUsage: use(100, 10)}); err != nil {
		t.Fatal(err)
	}
	c, err := s.GetCommitSummary(ctx, pid, sha)
	if err != nil || c.Done() || c.Error != "cut off" || c.Input != 100 {
		t.Fatalf("after failure: %+v %v", c, err)
	}
	// A success replaces the error and adds its tokens.
	if err := s.RecordCommitSummary(ctx, CommitSummary{ProjectID: pid, Commit: sha, Summary: "Adds a.txt.", ModelUsage: use(200, 20)}); err != nil {
		t.Fatal(err)
	}
	// A later failure (a concurrent attempt) keeps the summary.
	if err := s.RecordCommitSummary(ctx, CommitSummary{ProjectID: pid, Commit: sha, Error: "refused", ModelUsage: use(5, 0)}); err != nil {
		t.Fatal(err)
	}
	c, _ = s.GetCommitSummary(ctx, pid, sha)
	if !c.Done() || c.Summary != "Adds a.txt." || c.Error != "" || c.Input != 305 || c.Output != 30 || c.CacheRead != 3 || c.CacheWrite != 6 || c.Model != "claude-haiku-5-5" {
		t.Fatalf("after success: %+v", c)
	}
	if _, err := s.GetCommitSummary(ctx, other, sha); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other project sees the summary: %v", err)
	}

	usage, err := s.ProjectCommitSummaryUsage(ctx, pid)
	if err != nil || len(usage) != 1 || usage[0].Input != 305 || usage[0].Output != 30 {
		t.Fatalf("project usage: %+v %v", usage, err)
	}
	if u, _ := s.ProjectCommitSummaryUsage(ctx, other); len(u) != 0 {
		t.Fatalf("other project usage: %+v", u)
	}
	all, err := s.UsageSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || len(all) != 1 || all[0].Input != 305 {
		t.Fatalf("balance usage: %+v %v", all, err)
	}

	if err := s.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCommitSummary(ctx, pid, sha); !errors.Is(err, ErrNotFound) {
		t.Fatalf("summary outlived its project: %v", err)
	}
}
