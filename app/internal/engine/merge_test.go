package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/store"
)

type fakeMerger struct {
	mu   sync.Mutex
	msgs []string
	err  error
}

func (f *fakeMerger) MergeRun(_ context.Context, _ int64, msg string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, msg)
	if f.err != nil {
		return "", f.err
	}
	return "Merged agentflow/run-1 into main.", nil
}

func (f *fakeMerger) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

// TestMergeStep checks that a merge step merges after its approval without
// calling the model, and that a failed merge fails the run (issue #35).
func TestMergeStep(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Edit", PromptTemplate: "edit {{.Input}}"},
		{Name: "Commit", Kind: store.StepCommit},
		{Name: "Merge", Kind: store.StepMerge, PromptTemplate: "Ship {{.Input}}", RequiresApproval: true},
	})
	mer := &fakeMerger{}
	h.engine.opts.Committer = &fakeCommitter{}
	h.engine.opts.Merger = mer
	h.start()
	id := h.enqueue("login bug")
	h.waitStatus(id, store.RunAwaitingApproval)
	if len(mer.calls()) != 0 {
		t.Fatal("merged before approval")
	}
	if err := h.engine.Approve(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)
	msgs := mer.calls()
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "Ship login bug\n\n") || !strings.Contains(msgs[0], "AgentFlow-Run: ") {
		t.Fatalf("merge messages = %q", msgs)
	}
	st := h.steps(id)[2]
	if st.Status != store.StepSucceeded || !strings.HasPrefix(st.Output, "Merged ") || st.Model != "" {
		t.Fatalf("merge step = %+v", st)
	}
	if n := len(h.fake.Calls()); n != 1 {
		t.Fatalf("merge step called the model (%d calls)", n)
	}

	mer.err = errors.New("merge conflict in a.txt; nothing was merged")
	id2 := h.enqueue("other")
	h.waitStatus(id2, store.RunAwaitingApproval)
	if err := h.engine.Approve(context.Background(), id2); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id2, store.RunFailed)
	if st := h.steps(id2)[2]; st.Status != store.StepFailed || !strings.Contains(st.Error, "merge conflict") {
		t.Fatalf("failed merge step = %+v", st)
	}
}
