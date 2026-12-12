package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// MaxQueuedPerWorkflow bounds how many webhook or scheduled runs may wait in
// the queue for one workflow, so a misbehaving sender or a stalled project
// cannot pile up runs (and an API bill).
const MaxQueuedPerWorkflow = 10

// Schedule starts runs of a workflow on a timetable (issue #90).
type Schedule struct {
	WorkflowID   int64
	WorkflowName string
	ProjectID    int64
	Spec         string            // canonical text of a schedule.Spec
	Input        string            // run input of each scheduled run
	Variables    map[string]string // fixed variable values
	Enabled      bool
	NextRunAt    *time.Time // nil while disabled
	LastRunAt    *time.Time
	LastRunID    int64
	LastError    string // why the last firing started no run; "" = fine
	UpdatedAt    time.Time
}

const scheduleSelect = `SELECT s.workflow_id, w.name, w.project_id, s.spec, s.input, s.variables, s.enabled,
	s.next_run_at, s.last_run_at, COALESCE(s.last_run_id, 0), s.last_error, s.updated_at
	FROM workflow_schedules s JOIN workflows w ON w.id = s.workflow_id`

func scanSchedule(sc interface{ Scan(...any) error }) (Schedule, error) {
	var sch Schedule
	var vars string
	var next, last sql.NullTime
	err := sc.Scan(&sch.WorkflowID, &sch.WorkflowName, &sch.ProjectID, &sch.Spec, &sch.Input, &vars, &sch.Enabled,
		&next, &last, &sch.LastRunID, &sch.LastError, &sch.UpdatedAt)
	if err != nil {
		return sch, err
	}
	sch.NextRunAt, sch.LastRunAt = nullTime(next), nullTime(last)
	if err := json.Unmarshal([]byte(vars), &sch.Variables); err != nil || sch.Variables == nil {
		sch.Variables = map[string]string{}
	}
	return sch, nil
}

// GetSchedule returns a workflow's schedule, or ErrNotFound.
func (s *Store) GetSchedule(ctx context.Context, workflowID int64) (Schedule, error) {
	sch, err := scanSchedule(s.db.R.QueryRowContext(ctx, scheduleSelect+` WHERE s.workflow_id = ?`, workflowID))
	return sch, mapErr(err)
}

// SaveSchedule creates or replaces a workflow's schedule. The caller computes
// NextRunAt (nil when disabled). The last-run fields are kept.
func (s *Store) SaveSchedule(ctx context.Context, sch Schedule) error {
	vars, err := json.Marshal(sch.Variables)
	if err != nil {
		return err
	}
	if sch.Variables == nil {
		vars = []byte("{}")
	}
	var next any
	if sch.NextRunAt != nil {
		next = sch.NextRunAt.UTC()
	}
	_, err = s.db.W.ExecContext(ctx, `INSERT INTO workflow_schedules (workflow_id, spec, input, variables, enabled, next_run_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (workflow_id) DO UPDATE SET spec = excluded.spec, input = excluded.input, variables = excluded.variables,
			enabled = excluded.enabled, next_run_at = excluded.next_run_at, last_error = '', updated_at = excluded.updated_at`,
		sch.WorkflowID, sch.Spec, sch.Input, string(vars), boolInt(sch.Enabled), next, s.now())
	return mapErr(err)
}

// SetScheduleEnabled turns a schedule on (firing next at next) or off.
func (s *Store) SetScheduleEnabled(ctx context.Context, workflowID int64, enabled bool, next *time.Time) error {
	var n any
	if enabled && next != nil {
		n = next.UTC()
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflow_schedules SET enabled = ?, next_run_at = ?, updated_at = ? WHERE workflow_id = ?`,
		boolInt(enabled), n, s.now(), workflowID)
	if err != nil {
		return err
	}
	return affected(res)
}

// DeleteSchedule removes a workflow's schedule.
func (s *Store) DeleteSchedule(ctx context.Context, workflowID int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM workflow_schedules WHERE workflow_id = ?`, workflowID)
	if err != nil {
		return err
	}
	return affected(res)
}

// DueSchedules lists enabled schedules whose next run is at or before now.
func (s *Store) DueSchedules(ctx context.Context, now time.Time) ([]Schedule, error) {
	rows, err := s.db.R.QueryContext(ctx, scheduleSelect+` WHERE s.enabled = 1 AND s.next_run_at IS NOT NULL AND s.next_run_at <= ?
		ORDER BY s.next_run_at, s.workflow_id`, now.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Schedule
	for rows.Next() {
		sch, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sch)
	}
	return out, rows.Err()
}

// ClaimSchedule moves a due schedule's next run to next before the run is
// created, so a failure to create it can never make the schedule fire again
// in a loop. It reports false when the schedule is no longer due (edited,
// disabled or deleted meanwhile).
func (s *Store) ClaimSchedule(ctx context.Context, workflowID int64, now, next time.Time) (bool, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflow_schedules SET next_run_at = ?, last_run_at = ?
		WHERE workflow_id = ? AND enabled = 1 AND next_run_at IS NOT NULL AND next_run_at <= ?`,
		next.UTC(), now.UTC(), workflowID, now.UTC())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// SetScheduleResult records what a firing did: the run it started, or why it
// started none (runID 0).
func (s *Store) SetScheduleResult(ctx context.Context, workflowID, runID int64, errMsg string) error {
	var rid any
	if runID > 0 {
		rid = runID
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE workflow_schedules SET last_run_id = COALESCE(?, last_run_id), last_error = ? WHERE workflow_id = ?`,
		rid, errMsg, workflowID)
	return err
}
