package engine

import (
	"context"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestRerunFromStep covers issue #94: a rerun calls the model only from the
// chosen step on, sends the edited prompt, and later steps still receive the
// copied steps' results.
func TestRerunFromStep(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Plan", PromptTemplate: "plan {{.Input}}"},
		{Name: "Build", PromptTemplate: "build from {{step \"Plan\"}}"},
		{Name: "Review", PromptTemplate: "review {{step \"Build\"}} and {{step \"Plan\"}}"},
	})
	h.start()
	src := h.enqueue("shop")
	h.waitStatus(src, store.RunSucceeded)
	steps := h.steps(src)
	before := len(h.fake.Calls())

	edited := "build it in Go, from: output for: plan shop"
	id, err := h.store.CreateRerun(context.Background(), store.Rerun{SourceRunID: src, FromStepID: steps[1].ID, Prompt: &edited})
	if err != nil {
		t.Fatal(err)
	}
	h.engine.Notify()
	run := h.waitStatus(id, store.RunSucceeded)
	calls := h.fake.Calls()[before:]
	if len(calls) != 2 || calls[0].Prompt != edited || !strings.Contains(calls[1].Prompt, "and output for: plan shop") {
		var ps []string
		for _, c := range calls {
			ps = append(ps, c.Prompt)
		}
		t.Fatalf("calls %q", ps)
	}
	ns := h.steps(id)
	if !ns[0].Copied || ns[0].InputTokens != 0 || ns[1].Prompt != edited || ns[1].Copied {
		t.Fatalf("steps %+v", ns)
	}
	// Totals count only what this run executed (2 steps of 10 input tokens).
	if run.InputTokens != 20 {
		t.Fatalf("run input tokens %d", run.InputTokens)
	}
	evs, _ := h.store.ListEvents(context.Background(), store.EventFilter{RunID: id})
	for _, ev := range evs {
		if ev.Kind == "run.resumed" {
			t.Fatal("a fresh rerun was logged as resumed")
		}
	}
}
