package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// costly answers every step with 1M uncached input tokens of
// claude-opus-5-5: $4.00 at list price.
func costly(_ context.Context, req llm.Request) (llm.Result, error) {
	return llm.Result{Text: "done", StopReason: "end_turn", ServedModel: req.Model.ID, InputTokens: 1_000_000}, nil
}

func (h *harness) setRunCap(usd float64) {
	h.t.Helper()
	wf, _ := h.store.GetWorkflow(context.Background(), h.wfID)
	wf.CostCapUSD = usd
	if err := h.store.UpdateWorkflow(context.Background(), wf); err != nil {
		h.t.Fatal(err)
	}
}

// TestRunCostCap covers issue #92: a run whose spend reaches its cap fails
// with "budget exceeded" before its next model step. (A single request
// cannot be stopped half-way, so the first step may overshoot the cap.)
func TestRunCostCap(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "One", PromptTemplate: "a"}, {Name: "Two", PromptTemplate: "b"}})
	h.fake.Respond = costly
	h.setRunCap(3)
	h.start()
	id := h.enqueue("go")
	run := h.waitStatus(id, store.RunFailed)
	steps := h.steps(id)
	if steps[0].Status != store.StepSucceeded || steps[1].Status != store.StepFailed || !strings.Contains(run.Error, "budget exceeded") ||
		!strings.Contains(steps[1].Error, "$4.00 of its $3.00 cap") {
		t.Fatalf("run %q, steps %+v", run.Error, steps)
	}
	if n := len(h.fake.Calls()); n != 1 {
		t.Fatalf("%d model calls, want 1", n)
	}
	if run.CostCapUSD != 3 {
		t.Fatalf("cap not snapshotted: %v", run.CostCapUSD)
	}
	evs, _ := h.store.ListEvents(context.Background(), store.EventFilter{RunID: id})
	found := false
	for _, ev := range evs {
		found = found || ev.Kind == "run.budget"
	}
	if !found {
		t.Error("no run.budget event")
	}

	// Raising the workflow cap afterwards does not change the snapshot, but
	// a new run gets it.
	h.setRunCap(100)
	id2 := h.enqueue("again")
	h.waitStatus(id2, store.RunSucceeded)
}

// TestProjectCostCap: the project's monthly spend counts across runs, and the
// step's estimated input counts too.
func TestProjectCostCap(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "One", PromptTemplate: "a"}})
	h.fake.Respond = costly
	ctx := context.Background()
	run0, _ := h.store.GetRun(ctx, h.enqueue("first"))
	if err := h.store.SetProjectCostCap(ctx, run0.ProjectID, 3, store.CostCapMonth); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitStatus(run0.ID, store.RunSucceeded) // $4, past the $3 cap
	id := h.enqueue("second")
	run := h.waitStatus(id, store.RunFailed)
	if !strings.Contains(run.Error, "project Shop has spent $4.00 of its $3.00 monthly cap") {
		t.Fatalf("error %q", run.Error)
	}

	// An estimate that would pass the cap stops a step before it starts.
	if err := h.store.SetProjectCostCap(ctx, run0.ProjectID, 100, store.CostCapDay); err != nil {
		t.Fatal(err)
	}
	h.fake.Count = func(context.Context, llm.Request) (int64, error) { return 30_000_000, nil } // $120 of input
	id3 := h.enqueue("third")
	run3 := h.waitStatus(id3, store.RunFailed)
	if !strings.Contains(run3.Error, "estimated at $120.00") {
		t.Fatalf("estimate error %q", run3.Error)
	}
}

// TestCostCapStopsToolLoop: a running tool loop is stopped between turns once
// the cap is crossed.
func TestCostCapStopsToolLoop(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Work", PromptTemplate: "a"}})
	h.setRunCap(1)
	turns := 0
	h.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		if req.Continue == nil {
			return llm.Result{}, errors.New("no Continue hook on a capped run")
		}
		res := llm.Result{Text: "working", ServedModel: req.Model.ID, StopReason: "tool_use"}
		for {
			turns++
			res.InputTokens += 100_000 // $0.40 per turn
			if err := req.Continue(res); err != nil {
				return res, err
			}
		}
	}
	h.start()
	id := h.enqueue("go")
	run := h.waitStatus(id, store.RunFailed)
	st := h.steps(id)[0]
	if turns != 3 || !strings.Contains(run.Error, "budget exceeded: this run has cost $1.20 of its $1.00 cap") || st.InputTokens != 300_000 {
		t.Fatalf("turns %d, error %q, step tokens %d", turns, run.Error, st.InputTokens)
	}

	// Retry resets the step but not the spend: the run stops again at once,
	// without calling the model.
	calls := len(h.fake.Calls())
	if err := h.engine.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	run = h.waitStatus(id, store.RunFailed)
	if !strings.Contains(run.Error, "budget exceeded: this run has cost $1.20") || len(h.fake.Calls()) != calls {
		t.Fatalf("after retry: %q, %d new calls", run.Error, len(h.fake.Calls())-calls)
	}
}
