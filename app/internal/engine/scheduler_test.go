package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
)

// TestFireSchedules covers issue #90: a due schedule queues one run with
// trigger "schedule" and its fixed input, moves its next run forward, and
// collapses missed slots; failures are recorded without looping, and the
// webhook queue cap applies.
func TestFireSchedules(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Audit", PromptTemplate: "{{.Input}}"}})
	ctx := context.Background()
	now := time.Date(2026, 11, 22, 3, 0, 30, 0, time.UTC)
	h.engine.opts.Now = func() time.Time { return now }

	// Due a day ago: one run now, the next slot tomorrow (no catch-up runs).
	due := time.Date(2026, 11, 21, 3, 0, 0, 0, time.UTC)
	if err := h.store.SaveSchedule(ctx, store.Schedule{WorkflowID: h.wfID, Spec: "daily 03:00", Input: "nightly audit",
		Enabled: true, NextRunAt: &due}); err != nil {
		t.Fatal(err)
	}
	if n := h.engine.FireSchedules(ctx); n != 1 {
		t.Fatalf("queued %d runs, want 1", n)
	}
	if n := h.engine.FireSchedules(ctx); n != 0 {
		t.Fatalf("fired twice: %d", n)
	}
	sch, _ := h.store.GetSchedule(ctx, h.wfID)
	if want := time.Date(2026, 11, 23, 3, 0, 0, 0, time.UTC); sch.NextRunAt == nil || !sch.NextRunAt.Equal(want) {
		t.Fatalf("next run %v, want %v", sch.NextRunAt, want)
	}
	run, err := h.store.GetRun(ctx, sch.LastRunID)
	if err != nil || run.Trigger != TriggerSchedule || run.Input != "nightly audit" || run.Status != store.RunQueued {
		t.Fatalf("scheduled run: %+v %v", run, err)
	}
	evs, _ := h.store.ListEvents(ctx, store.EventFilter{RunID: run.ID})
	if len(evs) == 0 || evs[0].Kind != "run.created" {
		t.Fatalf("no run.created event: %+v", evs)
	}

	// An invalid variable value: no run, an error on the schedule, and the
	// next run still moves forward.
	now = now.Add(24 * time.Hour)
	if err := h.store.SaveSchedule(ctx, store.Schedule{WorkflowID: h.wfID, Spec: "every 1h", Variables: map[string]string{"gone": "x"},
		Enabled: true, NextRunAt: &now}); err != nil {
		t.Fatal(err)
	}
	if n := h.engine.FireSchedules(ctx); n != 0 {
		t.Fatalf("queued %d runs with a bad variable", n)
	}
	sch, _ = h.store.GetSchedule(ctx, h.wfID)
	if !strings.Contains(sch.LastError, "gone") || !sch.NextRunAt.After(now) {
		t.Fatalf("bad variable: %+v", sch)
	}

	// The queue cap: with 10 runs waiting nothing more is queued.
	for i := 0; i < store.MaxQueuedPerWorkflow; i++ {
		if _, err := h.store.CreateRun(ctx, h.wfID, "manual", "x"); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(2 * time.Hour)
	if err := h.store.SaveSchedule(ctx, store.Schedule{WorkflowID: h.wfID, Spec: "every 1h", Enabled: true, NextRunAt: &now}); err != nil {
		t.Fatal(err)
	}
	if n := h.engine.FireSchedules(ctx); n != 0 {
		t.Fatalf("queued past the cap: %d", n)
	}
	sch, _ = h.store.GetSchedule(ctx, h.wfID)
	if !strings.Contains(sch.LastError, "already queued") {
		t.Fatalf("cap error: %q", sch.LastError)
	}
	if n, _ := h.store.CountQueuedRuns(ctx, h.wfID); n != store.MaxQueuedPerWorkflow+1 {
		t.Fatalf("queued runs = %d", n)
	}
}

// TestSchedulerRunsInEngine checks that Start launches the ticker and the
// scheduled run executes.
func TestSchedulerRunsInEngine(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Audit", PromptTemplate: "{{.Input}}"}})
	h.engine.opts.ScheduleInterval = 10 * time.Millisecond
	ctx := context.Background()
	past := time.Now().Add(-time.Minute)
	if err := h.store.SaveSchedule(ctx, store.Schedule{WorkflowID: h.wfID, Spec: "every 24h", Input: "go",
		Enabled: true, NextRunAt: &past}); err != nil {
		t.Fatal(err)
	}
	h.start()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if sch, _ := h.store.GetSchedule(ctx, h.wfID); sch.LastRunID > 0 {
			if r, _ := h.store.GetRun(ctx, sch.LastRunID); r.Status == store.RunSucceeded {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("scheduled run did not run")
}
