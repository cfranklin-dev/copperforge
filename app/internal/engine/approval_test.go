package engine

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

func gatedSteps() []store.Step {
	return []store.Step{
		{Name: "Plan", PromptTemplate: "{{.Input}}"},
		{Name: "Ship", PromptTemplate: "{{.Previous}}", RequiresApproval: true},
	}
}

func TestApprovalGatePausesAndResumes(t *testing.T) {
	h := newHarness(t, gatedSteps())
	h.start()
	ctx := context.Background()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunAwaitingApproval)
	s := h.steps(id)
	if s[0].Status != store.StepSucceeded || s[1].Status != store.StepAwaitingApproval || len(h.fake.Calls()) != 1 {
		t.Fatalf("paused state wrong: %s %s calls=%d", s[0].Status, s[1].Status, len(h.fake.Calls()))
	}
	if err := h.engine.Approve(ctx, id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)
	if len(h.fake.Calls()) != 2 {
		t.Fatal("approved step did not run")
	}
	if err := h.engine.Approve(ctx, id); !errors.Is(err, store.ErrInvalidState) {
		t.Fatalf("double approve err = %v", err)
	}
	if s := h.steps(id); s[1].ApprovedAt == nil {
		t.Fatal("approval time not recorded")
	}
}

func TestRejectStopsRun(t *testing.T) {
	h := newHarness(t, gatedSteps())
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunAwaitingApproval)
	if got := h.rec.recorded(); len(got) != 0 {
		t.Fatalf("a paused run must not be recorded yet: %v", got)
	}
	if err := h.engine.Reject(context.Background(), id, "plan is wrong"); err != nil {
		t.Fatal(err)
	}
	h.engine.bg.Wait()
	if got := h.rec.recorded(); len(got) != 1 || got[0] != id {
		t.Fatalf("rejected run recorded %v", got)
	}
	r := h.waitStatus(id, store.RunCanceled)
	if !strings.Contains(r.Error, "plan is wrong") {
		t.Fatalf("error = %q", r.Error)
	}
	if s := h.steps(id); s[1].Status != store.StepCanceled {
		t.Fatalf("step status %s", s[1].Status)
	}
}

func TestCancelWhileAwaitingApproval(t *testing.T) {
	h := newHarness(t, gatedSteps())
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunAwaitingApproval)
	if ok, err := h.engine.Cancel(context.Background(), id); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	h.waitStatus(id, store.RunCanceled)
}

func TestRetryFromFailedStep(t *testing.T) {
	h := newHarness(t, twoSteps())
	var calls atomic.Int32
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		n := calls.Add(1)
		if n == 2 { // first attempt at step 2 fails
			return llm.Result{}, errors.New("transient")
		}
		return llm.Result{Text: "ok " + req.Prompt[:4], StopReason: "end_turn", InputTokens: 1, OutputTokens: 1}, nil
	}
	h.start()
	ctx := context.Background()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunFailed)
	if err := h.engine.Retry(ctx, id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)
	if calls.Load() != 3 {
		t.Fatalf("calls = %d; step 1 must not re-run", calls.Load())
	}
	if err := h.engine.Retry(ctx, id); !errors.Is(err, store.ErrInvalidState) {
		t.Fatalf("retrying a succeeded run: err = %v", err)
	}
}
