package engine

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

const testMergeCommit = "4f2a9c0d1e2b3a4f5c6d7e8f9a0b1c2d3e4f5a6b"

// commitMerger is a Merger that records a merge commit on the run, like
// gitrepo.Recorder.MergeRun.
type commitMerger struct{ st *store.Store }

func (m commitMerger) MergeRun(ctx context.Context, runID int64, _ string) (string, error) {
	return "Merged.", m.st.SetRunMergeCommit(ctx, runID, testMergeCommit)
}

type closeCall struct {
	projectID, ticketID, runID int64
	note                       string
}

type fakeTickets struct {
	mu    sync.Mutex
	calls []closeCall
}

func (f *fakeTickets) CloseTicket(_ context.Context, projectID, ticketID, runID int64, note string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, closeCall{projectID, ticketID, runID, note})
	return "Closed ticket.", nil
}

func (f *fakeTickets) all() []closeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]closeCall(nil), f.calls...)
}

// TestCloseTicketStep checks issue #36: a close-ticket step closes the
// run's ticket with the rendered note, references the merge commit by ID,
// calls no model, and fails a run that has no ticket. A manual run may name
// the ticket in a ticket_id variable; a webhook run may not.
func TestCloseTicketStep(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Fix", PromptTemplate: "fix {{.Input}}"},
		{Name: "Merge", Kind: store.StepMerge},
		{Name: "Close", Kind: store.StepCloseTicket, PromptTemplate: "Fixed: {{step \"Fix\"}}"},
	})
	tk := &fakeTickets{}
	h.engine.opts.Merger = commitMerger{h.store}
	h.engine.opts.Tickets = tk
	h.start()
	ctx := context.Background()
	wf, err := h.store.GetWorkflow(ctx, h.wfID)
	if err != nil {
		t.Fatal(err)
	}
	ticketID, err := h.store.CreateTicket(ctx, store.Ticket{ProjectID: wf.ProjectID, Title: "Login broken", Type: "bug", Priority: "high"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := h.store.CreateTicketRun(ctx, h.wfID, ticketID, "ticket text", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.Notify()
	if r := h.waitStatus(id, store.RunSucceeded); r.TicketID != ticketID || r.MergeCommit != testMergeCommit || r.Trigger != "ticket" {
		t.Fatalf("run = %+v", r)
	}
	calls := tk.all()
	if len(calls) != 1 {
		t.Fatalf("close calls = %+v", calls)
	}
	c := calls[0]
	if c.projectID != wf.ProjectID || c.ticketID != ticketID || c.runID != id {
		t.Fatalf("close call = %+v", c)
	}
	if want := "Merged into main as commit " + testMergeCommit + "."; !strings.HasPrefix(c.note, "Fixed: ") || !strings.HasSuffix(c.note, want) {
		t.Errorf("note = %q, want the rendered text then %q", c.note, want)
	}
	if strings.Contains(c.note, "run #") || strings.Contains(c.note, "agentflow/run-") || strings.Contains(c.note, `"Close"`) {
		t.Errorf("note shown to the submitter names the run or step: %q", c.note)
	}
	if st := h.steps(id)[2]; st.Status != store.StepSucceeded || st.Output != "Closed ticket." || st.Prompt != c.note || st.Model != "" {
		t.Fatalf("close step = %+v", st)
	}
	if n := len(h.fake.Calls()); n != 1 {
		t.Fatalf("model calls = %d, want 1 (only the agent step)", n)
	}

	// A manual run has no ticket: the step fails without closing anything.
	id2 := h.enqueue("manual")
	h.waitStatus(id2, store.RunFailed)
	if st := h.steps(id2)[2]; st.Status != store.StepFailed || !strings.Contains(st.Error, "no ticket") {
		t.Fatalf("close step without ticket = %+v", st)
	}
	if len(tk.all()) != 1 {
		t.Fatal("closed a ticket for a run without one")
	}

	// The ticket_id variable names the ticket for manual runs only.
	if _, err := h.store.CreateVariable(ctx, store.Variable{WorkflowID: h.wfID, Name: "ticket_id"}); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"ticket_id": strconv.FormatInt(ticketID, 10)}
	hook, _ := h.store.CreateRunWithVars(ctx, h.wfID, "webhook", "hook", vars)
	h.engine.Notify()
	h.waitStatus(hook, store.RunFailed)
	manual, _ := h.store.CreateRunWithVars(ctx, h.wfID, "manual", "by hand", vars)
	h.engine.Notify()
	h.waitStatus(manual, store.RunSucceeded)
	if calls := tk.all(); len(calls) != 2 || calls[1].ticketID != ticketID || calls[1].runID != manual {
		t.Fatalf("close calls = %+v", calls)
	}
}

// TestCloseTicketNote checks the note's defaults and that a note that
// already names the merge commit does not repeat it.
func TestCloseTicketNote(t *testing.T) {
	run := store.Run{ID: 7, WorkflowName: "Triage"}
	if n := closeTicketNote("", run, mergeData("")); n != "This ticket has been resolved." {
		t.Fatalf("default note = %q", n)
	}
	if n := closeTicketNote("Shipped in "+testMergeCommit[:7]+".", run, mergeData(testMergeCommit)); strings.Contains(n, "Merged into") {
		t.Fatalf("merge commit repeated: %q", n)
	}
	if n := closeTicketNote("Done.", run, mergeData(testMergeCommit)); n != "Done.\n\nMerged into main as commit "+testMergeCommit+"." {
		t.Fatalf("note = %q", n)
	}
}

func mergeData(commit string) (d prompt.Data) {
	d.Project.DefaultBranch = "main"
	d.Run.MergeCommit = commit
	return d
}
