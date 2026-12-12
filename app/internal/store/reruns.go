package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// MaxPromptOverride caps an edited prompt, like a step template.
const MaxPromptOverride = 200000

// Rerun describes a rerun of a finished run from one of its steps (issue
// #94).
type Rerun struct {
	SourceRunID int64
	FromStepID  int64             // a run step of the source run
	Vars        map[string]string // values replacing the source run's; names must exist there
	Prompt      *string           // edited prompt for the chosen step; nil = render its template
}

// RerunProblem says why a run cannot be rerun from step i of steps, or "".
// The run must be a finished top-level run, the step must have been reached,
// and every step before it must have succeeded or been skipped by its
// condition, since those results are copied. Copying a commit, merge or
// close-ticket step that ran would claim an effect the new run never had
// (nothing on its branch, no merge, a ticket closed twice later), so the
// rerun must start at or before such a step.
func RerunProblem(run Run, steps []RunStep, i int) string {
	switch {
	case run.Active():
		return "the run has not finished"
	case run.ParentRunID != 0:
		return "a sub-workflow run is rerun through its parent"
	case i < 0 || i >= len(steps):
		return "no such step"
	case steps[i].Status == StepPending:
		return "the run never reached this step"
	}
	for _, st := range steps[:i] {
		if st.Status != StepSucceeded && !(st.Status == StepSkipped && st.SkipReason != "") {
			return fmt.Sprintf("earlier step %q did not succeed", st.Name)
		}
	}
	for _, st := range steps[:i] {
		if st.Status == StepSucceeded && (st.IsCommit() || st.IsMerge() || st.IsCloseTicket()) {
			return fmt.Sprintf("earlier step %q (%s) acted on the repository or a ticket, which a rerun cannot copy; rerun from that step or an earlier one, or use Retry",
				st.Name, strings.ReplaceAll(st.Kind, "_", " "))
		}
	}
	return ""
}

// CreateRerun creates a queued run of the source run's workflow that copies
// the source's step snapshots: the steps before the chosen one keep their
// results (marked copied, with no token usage, so caps and totals count
// them once), the chosen step and the rest are pending. The trigger, input,
// ticket, repository base and cap come from the source run, so conditions
// such as eq .Run.Trigger "ticket" decide as they did there; the changes the
// copied steps staged become pending changes of the new run, so later steps
// see the same files. It returns
// ErrInvalidState with the reason when the source cannot be rerun from that
// step, and an error wrapping ErrInvalidVariable for bad variable values.
func (s *Store) CreateRerun(ctx context.Context, o Rerun) (int64, error) {
	if o.Prompt != nil && len([]rune(*o.Prompt)) > MaxPromptOverride {
		return 0, fmt.Errorf("%w: the prompt is too long (%d characters max)", ErrInvalidVariable, MaxPromptOverride)
	}
	src, err := s.GetRun(ctx, o.SourceRunID)
	if err != nil {
		return 0, err
	}
	steps, err := s.ListRunSteps(ctx, src.ID)
	if err != nil {
		return 0, err
	}
	idx := -1
	for i, st := range steps {
		if st.ID == o.FromStepID {
			idx = i
		}
	}
	if idx < 0 {
		return 0, ErrNotFound
	}
	if p := RerunProblem(src, steps, idx); p != "" {
		return 0, fmt.Errorf("%w: %s", ErrInvalidState, p)
	}
	from := steps[idx]
	if o.Prompt != nil && from.NoModel() {
		return 0, fmt.Errorf("%w: only agent steps take an edited prompt", ErrInvalidState)
	}

	var runID int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if err := workflowEnabled(ctx, tx, src.WorkflowID); err != nil {
			return err
		}
		vars, err := rerunVariables(ctx, tx, src, o.Vars)
		if err != nil {
			return err
		}
		varsJSON, err := json.Marshal(vars)
		if err != nil {
			return err
		}
		now := s.now()
		if runID, err = allocRunID(ctx, tx, now); err != nil {
			return err
		}
		merge := "" // copied steps never include a merge that ran (RerunProblem)
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs (id, workflow_id, trigger, input, variables, status, created_at, ticket_id,
			repo_base, merge_commit, cost_cap_usd, rerun_of, rerun_from)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, src.WorkflowID, src.Trigger, src.Input, string(varsJSON), RunQueued, now, nullID(src.TicketID),
			src.RepoBase, merge, src.CostCapUSD, src.ID, from.Position); err != nil {
			return err
		}
		const snapshot = `name, agent_name, model, effort, max_tokens, system_prompt, skip_base_prompt, base_modules, prompt_template,
			requires_approval, condition, repo_access, kind, batch, sub_workflows, sandbox, command, allow_failure`
		// Earlier steps: results copied, tokens left at zero.
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_steps (run_id, position, `+snapshot+`, status, prompt, output, result,
			stop_reason, served_model, skip_reason, error, actions, approved_at, started_at, finished_at, copied)
			SELECT ?, position, `+snapshot+`, status, prompt, output, result, stop_reason, served_model, skip_reason, error, actions,
				approved_at, started_at, finished_at, 1
			FROM run_steps WHERE run_id = ? AND position < ?`, runID, src.ID, from.Position); err != nil {
			return err
		}
		override := ""
		if o.Prompt != nil {
			override = *o.Prompt
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_steps (run_id, position, `+snapshot+`, status, prompt_override)
			SELECT ?, position, `+snapshot+`, ?, CASE WHEN position = ? THEN ? ELSE '' END
			FROM run_steps WHERE run_id = ? AND position >= ?`, runID, StepPending, from.Position, override, src.ID, from.Position); err != nil {
			return err
		}
		// The latest change per path the copied steps staged (dropped ones
		// excluded) is pending here. No copied step committed anything.
		_, err = tx.ExecContext(ctx, `INSERT INTO run_changes (run_id, run_step_id, path, content, deleted, created_at)
			SELECT ?, ns.id, c.path, c.content, c.deleted, ?
			FROM run_changes c
			JOIN run_steps os ON os.id = c.run_step_id
			JOIN run_steps ns ON ns.run_id = ? AND ns.position = os.position
			WHERE c.id IN (SELECT MAX(c2.id) FROM run_changes c2 JOIN run_steps s2 ON s2.id = c2.run_step_id
				WHERE c2.run_id = ? AND c2.dropped = 0 AND s2.position < ? GROUP BY c2.path)
			ORDER BY c.id`, runID, now, runID, src.ID, from.Position)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrInvalidVariable) {
			return 0, err
		}
		return 0, mapErr(err)
	}
	return runID, nil
}

// rerunVariables starts from the source run's values and applies changes:
// only names the source run has, checked against the workflow's current
// choices for that name when it still declares it.
func rerunVariables(ctx context.Context, tx *sql.Tx, src Run, changes map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(src.Variables))
	for k, v := range src.Variables {
		out[k] = v
	}
	if len(changes) == 0 {
		return out, nil
	}
	defs, err := listVariables(ctx, tx, src.WorkflowID)
	if err != nil {
		return nil, err
	}
	byName := map[string]Variable{}
	for _, d := range defs {
		byName[d.Name] = d
	}
	var unknown []string
	for name, val := range changes {
		if _, ok := src.Variables[name]; !ok {
			unknown = append(unknown, name)
			continue
		}
		if len([]rune(val)) > MaxVariableValue {
			return nil, fmt.Errorf("%w: value of %s is too long (%d characters max)", ErrInvalidVariable, name, MaxVariableValue)
		}
		if d, ok := byName[name]; ok && !d.Allows(val) {
			return nil, fmt.Errorf("%w: %s must be one of %s", ErrInvalidVariable, name, strings.Join(d.Choices, ", "))
		}
		out[name] = val
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, fmt.Errorf("%w: the run has no variable named %s", ErrInvalidVariable, strings.Join(unknown, ", "))
	}
	return out, nil
}
