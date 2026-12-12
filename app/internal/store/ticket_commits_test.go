package store

import (
	"context"
	"testing"
)

// TestTicketCommits checks issue #120's link from tickets to commits: only
// ticket runs record, repeats are ignored, and the link outlives the run.
func TestTicketCommits(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	tid, err := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Broken", Type: "bug", Priority: "high"})
	if err != nil {
		t.Fatal(err)
	}
	wid, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Fix"}, []Step{{Name: "Code", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	rid, err := s.CreateTicketRun(ctx, wid, tid, "x", nil)
	if err != nil {
		t.Fatal(err)
	}
	run, _ := s.GetRun(ctx, rid)
	const c1, c2 = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	for _, c := range []struct{ hash, kind string }{{c1, TicketCommitChange}, {c2, TicketCommitMerge}, {c1, TicketCommitChange}, {"", TicketCommitMerge}} {
		if err := s.AddTicketCommit(ctx, run, c.hash, c.kind); err != nil {
			t.Fatal(err)
		}
	}
	plain, _ := s.CreateRun(ctx, wid, "manual", "y")
	prun, _ := s.GetRun(ctx, plain)
	if err := s.AddTicketCommit(ctx, prun, "3333333333333333333333333333333333333333", TicketCommitChange); err != nil {
		t.Fatal(err)
	}
	got, err := s.TicketCommits(ctx, tid, 999)
	if err != nil {
		t.Fatal(err)
	}
	cs := got[tid]
	if len(got) != 1 || len(cs) != 2 || cs[0].Commit != c1 || cs[0].Kind != TicketCommitChange || cs[1].Kind != TicketCommitMerge ||
		cs[0].RunID != rid || cs[0].ProjectID != pid || cs[0].Short() != "1111111" {
		t.Fatalf("commits = %+v", got)
	}
	if err := s.DeleteWorkflow(ctx, wid); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.TicketCommits(ctx, tid); len(got[tid]) != 2 || got[tid][0].RunID != 0 {
		t.Fatalf("after deleting the runs: %+v", got)
	}
	if got, _ := s.TicketCommits(ctx); len(got) != 0 {
		t.Fatalf("no IDs: %+v", got)
	}
}
