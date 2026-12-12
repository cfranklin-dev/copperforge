package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// TicketWork is what Copperforge is doing for a ticket right now (issue
// #160): its newest active run and the step that run is on. A step of a
// sub-workflow run started by it counts as the run's own.
type TicketWork struct {
	RunID        int64
	RunStatus    string // queued, running or awaiting_approval
	WorkflowName string
	// The current step; empty when the run has none running (queued, or
	// between steps).
	StepName   string
	StepKind   string
	StepStatus string
	AgentName  string
	Action     string // the step's latest action summary (admin only)
	LastTool   string // the tool the step called last, or ""
	StartedAt  *time.Time
}

// ActiveTicketWork returns the ticket's newest queued, running or paused
// run with its current step, or ErrNotFound when no run works on it.
func (s *Store) ActiveTicketWork(ctx context.Context, ticketID int64) (TicketWork, error) {
	var w TicketWork
	err := s.db.R.QueryRowContext(ctx, `SELECT r.id, r.status, wf.name FROM runs r JOIN workflows wf ON wf.id = r.workflow_id
		WHERE r.ticket_id = ? AND r.parent_run_id IS NULL AND r.status IN ('queued', 'running', 'awaiting_approval')
		ORDER BY r.id DESC LIMIT 1`, ticketID).Scan(&w.RunID, &w.RunStatus, &w.WorkflowName)
	if err != nil {
		return w, mapErr(err)
	}
	// The current step: a running (or approval-waiting) step of a child run
	// first, since the parent's workflows step only waits for it.
	var started sql.NullTime
	err = s.db.R.QueryRowContext(ctx, `SELECT rs.name, rs.kind, rs.status, rs.agent_name, rs.actions, rs.last_tool, rs.started_at
		FROM run_steps rs JOIN runs r ON r.id = rs.run_id
		WHERE (r.id = ? OR r.parent_run_id = ?) AND rs.status IN ('running', 'awaiting_approval')
		ORDER BY (r.id = ?), rs.started_at DESC, rs.id DESC LIMIT 1`, w.RunID, w.RunID, w.RunID).
		Scan(&w.StepName, &w.StepKind, &w.StepStatus, &w.AgentName, &w.Action, &w.LastTool, &started)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return w, nil
	case err != nil:
		return w, err
	}
	w.StartedAt = nullTime(started)
	w.Action = RunStep{Actions: w.Action}.LatestAction()
	return w, nil
}
