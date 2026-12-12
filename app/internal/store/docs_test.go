package store

import (
	"context"
	"testing"
)

// TestQueueDocsRun covers issue #105: a docs run has trigger "docs", is
// pinned to the given base and snapshots the workflow's spend cap; while it
// waits, further requests re-pin it instead of queueing more runs, and once
// it has started a new run is queued.
func TestQueueDocsRun(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Update docs", CostCapUSD: 2}, []Step{
		{Name: "Write docs", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: RepoWrite},
		{Name: "Commit", Kind: StepCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, created, err := s.QueueDocsRun(ctx, wfID, "after merge one", "aaa")
	if err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	r, _ := s.GetRun(ctx, first)
	if r.Trigger != TriggerDocs || r.RepoBase != "aaa" || r.CostCapUSD != 2 || r.Status != RunQueued || r.Input != "after merge one" {
		t.Fatalf("run: %+v", r)
	}
	// A manual run of the same workflow is not a docs run to fold into.
	manual, _ := s.CreateRun(ctx, wfID, "manual", "x")
	again, created, err := s.QueueDocsRun(ctx, wfID, "after merge two", "bbb")
	if err != nil || created || again != first {
		t.Fatalf("second: %d %v %v", again, created, err)
	}
	if r, _ = s.GetRun(ctx, first); r.RepoBase != "bbb" || r.Input != "after merge two" {
		t.Fatalf("not re-pinned: %q %q", r.RepoBase, r.Input)
	}
	// Once claimed, a later merge queues a fresh run.
	claimed, _, err := s.ClaimNextRun(ctx)
	if err != nil || claimed != first {
		t.Fatalf("claim: %d %v", claimed, err)
	}
	third, created, err := s.QueueDocsRun(ctx, wfID, "after merge three", "ccc")
	if err != nil || !created || third == first || third == manual {
		t.Fatalf("third: %d %v %v", third, created, err)
	}
	if r, _ = s.GetRun(ctx, first); r.RepoBase != "bbb" {
		t.Fatal("a started run was re-pinned")
	}
}
