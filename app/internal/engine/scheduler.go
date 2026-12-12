package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"copperforge/internal/schedule"
	"copperforge/internal/store"
)

// TriggerSchedule is the trigger of runs started by a workflow schedule
// (issue #90).
const TriggerSchedule = "schedule"

// scheduler queues runs of due workflow schedules until ctx is cancelled.
func (e *Engine) scheduler(ctx context.Context) {
	defer e.wg.Done()
	t := time.NewTicker(e.opts.ScheduleInterval)
	defer t.Stop()
	for {
		e.FireSchedules(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// FireSchedules queues one run for every schedule that is due now and
// returns how many runs it queued. Each due schedule first moves its next run
// forward (missed slots collapse into this one run), so a failure to create
// the run is recorded on the schedule and never retried in a loop. Like
// webhooks, a schedule queues nothing while MaxQueuedPerWorkflow runs of the
// workflow are already waiting.
func (e *Engine) FireSchedules(ctx context.Context) int {
	now := e.opts.Now().UTC()
	due, err := e.store.DueSchedules(ctx, now)
	if err != nil {
		if ctx.Err() == nil {
			e.log.Error("load due schedules", "err", err)
		}
		return 0
	}
	queued := 0
	for _, sch := range due {
		if ctx.Err() != nil {
			break
		}
		if e.fireSchedule(ctx, sch, now) {
			queued++
		}
	}
	if queued > 0 {
		e.Notify()
	}
	return queued
}

func (e *Engine) fireSchedule(ctx context.Context, sch store.Schedule, now time.Time) bool {
	spec, err := schedule.Parse(sch.Spec)
	if err != nil {
		// Only a hand-edited database gets here; stop instead of looping.
		_ = e.store.SetScheduleEnabled(ctx, sch.WorkflowID, false, nil)
		_ = e.store.SetScheduleResult(ctx, sch.WorkflowID, 0, "invalid schedule, disabled: "+err.Error())
		return false
	}
	ok, err := e.store.ClaimSchedule(ctx, sch.WorkflowID, now, spec.After(*sch.NextRunAt, now))
	if err != nil || !ok {
		if err != nil {
			e.log.Error("claim schedule", "workflow", sch.WorkflowID, "err", err)
		}
		return false
	}
	fail := func(level, msg string) bool {
		_ = e.store.SetScheduleResult(ctx, sch.WorkflowID, 0, msg)
		_ = e.store.AddProjectEvent(ctx, sch.ProjectID, level, "schedule.skipped",
			fmt.Sprintf("Scheduled run of %s not started: %s", sch.WorkflowName, msg))
		return false
	}
	n, err := e.store.CountQueuedRuns(ctx, sch.WorkflowID)
	if err != nil {
		return fail("error", "could not count queued runs")
	}
	if n >= store.MaxQueuedPerWorkflow {
		return fail("warn", fmt.Sprintf("%d runs of this workflow are already queued", n))
	}
	runID, err := e.store.CreateRunWithVars(ctx, sch.WorkflowID, TriggerSchedule, sch.Input, sch.Variables)
	switch {
	case errors.Is(err, store.ErrNoSteps), errors.Is(err, store.ErrInvalidVariable), errors.Is(err, store.ErrWorkflowDisabled):
		return fail("error", err.Error())
	case err != nil:
		e.log.Error("scheduled run", "workflow", sch.WorkflowID, "err", err)
		return fail("error", "internal error creating the run")
	}
	_ = e.store.SetScheduleResult(ctx, sch.WorkflowID, runID, "")
	_ = e.store.AddEvent(ctx, runID, "info", "run.created",
		fmt.Sprintf("Run #%d of %s queued (%s)", runID, sch.WorkflowName, TriggerSchedule))
	return true
}
