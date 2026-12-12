package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// ParseWorkflowIDs parses a workflows step's comma-separated workflow IDs
// (issue #48), keeping their order and dropping duplicates.
func ParseWorkflowIDs(s string) ([]int64, error) {
	var out []int64
	seen := map[int64]bool{}
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		id, err := strconv.ParseInt(f, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid workflow ID %q", f)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out, nil
}

// SubWorkflowProblem says why a workflow's steps cannot run as a
// sub-workflow, or returns "". Sub-workflows run unattended inside their
// parent's step, so they cannot wait for approval, and they cannot start
// sub-workflows themselves (which also rules out recursion).
func SubWorkflowProblem(steps []store.RunStep) string {
	for _, st := range steps {
		switch {
		case st.RequiresApproval:
			return fmt.Sprintf("step %q requires approval", st.Name)
		case st.IsWorkflows():
			return fmt.Sprintf("step %q runs sub-workflows itself", st.Name)
		}
	}
	return ""
}

// runWorkflows executes a workflows step (issue #48): it starts one run of
// each listed workflow of the project, all in parallel, with the rendered
// step template (or the run input) as their input, waits for them, and
// passes each one's final result on. The child runs execute on this worker,
// never through the queue, so they cannot be held back by the
// one-run-per-project rule or by a shortage of workers. After a restart the
// step reuses the children that already succeeded.
func (e *Engine) runWorkflows(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep, data prompt.Data) stepOutcome {
	bg := context.WithoutCancel(ctx)
	fail := func(status, msg, output string) stepOutcome {
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: status, Output: output, Error: msg})
		return stepOutcome{status: status, err: msg}
	}
	if run.ParentRunID != 0 {
		return fail(store.StepFailed, "a sub-workflow cannot start further sub-workflows", "")
	}
	ids, err := ParseWorkflowIDs(st.SubWorkflows)
	if err != nil {
		return fail(store.StepFailed, err.Error(), "")
	}
	if len(ids) == 0 {
		return fail(store.StepFailed, "the step lists no workflows to run", "")
	}
	if containsID(ids, run.WorkflowID) {
		return fail(store.StepFailed, "a workflow cannot run itself as a sub-workflow", "")
	}
	input, err := optionalMessage(st.PromptTemplate, data)
	if err != nil {
		return fail(store.StepFailed, "input template: "+err.Error(), "")
	}
	if input == "" {
		input = run.Input
	}
	if err := e.store.StartRunStep(ctx, st.ID, input); err != nil {
		return stepOutcome{status: store.StepFailed, err: "start step: " + err.Error()}
	}
	e.broker.Publish(run.ID, Event{Type: EventStatus})

	done := map[int64]store.Run{}
	if earlier, err := e.store.ListChildRuns(bg, run.ID, st.ID); err == nil {
		for _, c := range earlier {
			if c.Status == store.RunSucceeded {
				done[c.WorkflowID] = c
			}
		}
	}
	results := make([]childResult, len(ids))
	var wg sync.WaitGroup
	for i, wf := range ids {
		if c, ok := done[wf]; ok {
			results[i] = e.childResult(bg, c)
			continue
		}
		childID, err := e.store.CreateChildRun(bg, wf, run.ID, st.ID, input)
		if err != nil {
			msg := err.Error()
			if errors.Is(err, store.ErrNotFound) {
				msg = "it is not a workflow of this project"
			}
			results[i] = childResult{err: fmt.Sprintf("workflow #%d: %s", wf, msg)}
			continue
		}
		_ = e.store.AddEvent(bg, run.ID, "info", "run.sub_workflow",
			fmt.Sprintf("Run #%d started sub-workflow run #%d (step %q)", run.ID, childID, st.Name))
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = e.executeChild(ctx, log, childID)
		}()
	}
	wg.Wait()
	if ctx.Err() != nil && context.Cause(ctx) != errCanceledByUser {
		// Shutdown: leave the step running; it resumes after the restart.
		return stepOutcome{status: store.StepFailed, err: "interrupted"}
	}

	var out strings.Builder
	var failed []string
	for _, r := range results {
		if r.err != "" {
			failed = append(failed, r.err)
			continue
		}
		fmt.Fprintf(&out, "## %s (run #%d)\n\n%s\n\n", r.run.WorkflowName, r.run.ID, strings.TrimSpace(r.output))
	}
	output := strings.TrimSpace(out.String())
	if context.Cause(ctx) == errCanceledByUser {
		return fail(store.StepCanceled, "canceled by user", output)
	}
	if len(failed) > 0 {
		return fail(store.StepFailed, "sub-workflows failed: "+strings.Join(failed, "; "), output)
	}
	if err := e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepSucceeded, Output: output}); err != nil {
		return stepOutcome{status: store.StepFailed, err: "save result: " + err.Error()}
	}
	log.Info("workflows step succeeded", "step", st.Name, "runs", len(ids))
	return stepOutcome{status: store.StepSucceeded, output: output}
}

func containsID(ids []int64, id int64) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// childResult is the outcome of one sub-workflow run.
type childResult struct {
	run    store.Run
	output string // the run's final result
	err    string // why it did not succeed; "" = succeeded
}

// childResult reads a finished child run's outcome: its last succeeded
// step's result.
func (e *Engine) childResult(ctx context.Context, r store.Run) childResult {
	res := childResult{run: r}
	if r.Status != store.RunSucceeded {
		res.err = fmt.Sprintf("run #%d of %s %s", r.ID, r.WorkflowName, r.Status)
		if r.Error != "" {
			res.err += ": " + r.Error
		}
		return res
	}
	steps, err := e.store.ListRunSteps(ctx, r.ID)
	if err != nil {
		res.err = fmt.Sprintf("run #%d: load steps: %s", r.ID, err)
		return res
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if steps[i].Status == store.StepSucceeded {
			res.output = steps[i].Passed()
			break
		}
	}
	return res
}

// executeChild runs a sub-workflow run to completion on the calling
// goroutine. It can be canceled on its own (its ID is registered like a
// worker's run) or with its parent.
func (e *Engine) executeChild(parent context.Context, plog *slog.Logger, runID int64) childResult {
	ctx, cancel := context.WithCancelCause(parent)
	e.mu.Lock()
	e.cancels[runID] = func() { cancel(errCanceledByUser) }
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, runID)
		e.mu.Unlock()
		cancel(nil)
	}()
	log := plog.With("child_run", runID)
	bg := context.WithoutCancel(ctx)
	run, err := e.store.GetRun(bg, runID)
	if err != nil {
		return childResult{err: fmt.Sprintf("run #%d: %s", runID, err)}
	}
	e.broker.Publish(runID, Event{Type: EventStatus})
	steps, err := e.store.ListRunSteps(bg, runID)
	var out outcome
	switch {
	case err != nil:
		out = outcome{store.RunFailed, "load steps: " + err.Error()}
	case SubWorkflowProblem(steps) != "":
		out = outcome{store.RunFailed, "cannot run as a sub-workflow: " + SubWorkflowProblem(steps)}
	default:
		out = e.runSteps(ctx, log, run)
	}
	if parent.Err() != nil && context.Cause(parent) != errCanceledByUser {
		// Shutdown: RequeueInterrupted cancels the child at the next start
		// and the parent step starts it again.
		return childResult{run: run, err: "interrupted"}
	}
	if out.status == store.RunAwaitingApproval { // cannot happen after the check above
		out = outcome{store.RunFailed, "a sub-workflow cannot wait for approval"}
	}
	e.finish(ctx, run, out)
	r, err := e.store.GetRun(bg, runID)
	if err != nil {
		return childResult{run: run, err: fmt.Sprintf("run #%d: %s", runID, err)}
	}
	return e.childResult(bg, r)
}
