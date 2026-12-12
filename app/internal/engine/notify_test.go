package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

type fakeNotifier struct {
	mu     sync.Mutex
	events []string
}

func (f *fakeNotifier) RunEvent(_ context.Context, run store.Run, event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *fakeNotifier) got() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.events, ",")
}

// TestNotifierEvents covers issue #91: the engine reports approval waits,
// failures and successes of top-level runs.
func TestNotifierEvents(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Plan", PromptTemplate: "x"}, {Name: "Ship", PromptTemplate: "y", RequiresApproval: true}})
	n := &fakeNotifier{}
	h.engine.opts.Notifier = n
	h.start()

	id := h.enqueue("go")
	h.waitStatus(id, store.RunAwaitingApproval)
	if err := h.engine.Approve(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)

	h.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) { return llm.Result{}, errors.New("boom") }
	id2 := h.enqueue("again")
	h.waitStatus(id2, store.RunFailed)
	deadline := time.Now().Add(30 * time.Second)
	for n.got() != "run.awaiting_approval,run.succeeded,run.failed" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := n.got(); got != "run.awaiting_approval,run.succeeded,run.failed" {
		t.Fatalf("events %q", got)
	}
}
