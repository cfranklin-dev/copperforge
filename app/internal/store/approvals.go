package store

import (
	"context"
	"database/sql"
	"errors"
)

// ErrInvalidState is returned when a run is not in a state that allows the action.
var ErrInvalidState = errors.New("run is not in a state that allows this action")

// PauseForApproval marks a step and its run as awaiting human approval.
func (s *Store) PauseForApproval(ctx context.Context, runID, stepID int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ? WHERE id = ? AND run_id = ?`, StepAwaitingApproval, stepID, runID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE runs SET status = ? WHERE id = ?`, RunAwaitingApproval, runID)
		return err
	})
}

// ApproveStep approves the paused step and re-queues the run. It returns the
// approved step's name.
func (s *Store) ApproveStep(ctx context.Context, runID int64) (string, error) {
	var name string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT s.id, s.name FROM run_steps s JOIN runs r ON r.id = s.run_id
			WHERE s.run_id = ? AND s.status = ? AND r.status = ?`, runID, StepAwaitingApproval, RunAwaitingApproval).Scan(&id, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidState
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, approved_at = ? WHERE id = ?`, StepPending, s.now(), id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE runs SET status = ? WHERE id = ?`, RunQueued, runID)
		return err
	})
	return name, err
}

// RejectStep ends a paused run. The step records the reviewer's reason.
func (s *Store) RejectStep(ctx context.Context, runID int64, reason string) (string, error) {
	var name string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT s.id, s.name FROM run_steps s JOIN runs r ON r.id = s.run_id
			WHERE s.run_id = ? AND s.status = ? AND r.status = ?`, runID, StepAwaitingApproval, RunAwaitingApproval).Scan(&id, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidState
		}
		if err != nil {
			return err
		}
		msg := "Rejected by reviewer"
		if reason != "" {
			msg += ": " + reason
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, error = ?, finished_at = ? WHERE id = ?`, StepCanceled, msg, now, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, finished_at = ? WHERE run_id = ? AND status = ?`, StepSkipped, now, runID, StepPending); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE id = ?`,
			RunCanceled, "Step \""+name+"\" "+lowerFirst(msg), now, runID)
		return err
	})
	return name, err
}

// RetryRun re-queues a failed or canceled run. Steps that did not succeed are
// reset to pending; successful steps keep their output and are not re-run.
func (s *Store) RetryRun(ctx context.Context, runID int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = '', finished_at = NULL
			WHERE id = ? AND status IN (?, ?) AND parent_run_id IS NULL`, RunQueued, runID, RunFailed, RunCanceled)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrInvalidState
		}
		// Keep what the discarded attempts cost: spend caps and the balance
		// tracker still count it (issue #92).
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_spend (run_id, model, batch, input_tokens, cache_read_tokens, cache_write_tokens,
			output_tokens, spent_at)
			SELECT run_id, CASE WHEN served_model != '' THEN served_model ELSE model END, batch, input_tokens, cache_read_tokens,
				cache_write_tokens, output_tokens, COALESCE(finished_at, started_at, ?)
			FROM run_steps WHERE run_id = ? AND status <> ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0`, s.now(), runID, StepSucceeded); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, output = '', error = '', stop_reason = '', served_model = '',
			prompt = '', input_tokens = 0, output_tokens = 0, cache_read_tokens = 0, cache_write_tokens = 0, result = '', batch_id = '',
			started_at = NULL, finished_at = NULL, skip_reason = ''
			WHERE run_id = ? AND status <> ?`, StepPending, runID, StepSucceeded)
		return err
	})
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return string(s[0]|0x20) + s[1:]
}
