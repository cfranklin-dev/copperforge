package store

import (
	"context"
	"database/sql"
	"time"
)

// Deployment troubleshooting (issue #114): Claude reads a deployment's log
// and settings, runs fixed read-only diagnostics over SSH and writes a
// report. One session per deployment at a time; the page shows the latest.

// Troubleshoot statuses.
const (
	TroubleshootRunning   = "running"
	TroubleshootSucceeded = "succeeded"
	TroubleshootFailed    = "failed"
)

// Troubleshoot is one troubleshooting session of a deployment.
type Troubleshoot struct {
	ID           int64
	DeploymentID int64
	ProjectID    int64
	Status       string
	Report       string // Claude's Markdown report
	Log          string // the diagnostics run, with their output
	Error        string
	ModelUsage
	Actor      string
	CreatedAt  time.Time
	FinishedAt *time.Time
}

// Running reports whether the session has not ended.
func (t Troubleshoot) Running() bool { return t.Status == TroubleshootRunning }

const troubleshootCols = `id, deployment_id, project_id, status, report, log, error, model,
	input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, actor, created_at, finished_at`

func scanTroubleshoot(sc interface{ Scan(...any) error }) (Troubleshoot, error) {
	var t Troubleshoot
	var finished sql.NullTime
	err := sc.Scan(&t.ID, &t.DeploymentID, &t.ProjectID, &t.Status, &t.Report, &t.Log, &t.Error, &t.Model,
		&t.Input, &t.CacheRead, &t.CacheWrite, &t.Output, &t.Actor, &t.CreatedAt, &finished)
	if err != nil {
		return t, mapErr(err)
	}
	t.FinishedAt = nullTime(finished)
	return t, nil
}

// CreateTroubleshoot starts a troubleshooting session of a deployment. A
// deployment with a running session gets ErrConflict.
func (s *Store) CreateTroubleshoot(ctx context.Context, deploymentID int64) (int64, error) {
	actor := ""
	if a, ok := ActorFrom(ctx); ok {
		actor = a.Name
	}
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var projectID int64
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM deployments WHERE id = ?`, deploymentID).Scan(&projectID); err != nil {
			return mapErr(err)
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_troubleshoots WHERE deployment_id = ? AND status = ?`,
			deploymentID, TroubleshootRunning).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return ErrConflict
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO deploy_troubleshoots (deployment_id, project_id, status, actor, created_at)
			VALUES (?, ?, ?, ?, ?)`, deploymentID, projectID, TroubleshootRunning, actor, s.now())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// GetTroubleshoot returns one session.
func (s *Store) GetTroubleshoot(ctx context.Context, id int64) (Troubleshoot, error) {
	return scanTroubleshoot(s.db.R.QueryRowContext(ctx, `SELECT `+troubleshootCols+` FROM deploy_troubleshoots WHERE id = ?`, id))
}

// LatestTroubleshoot returns a deployment's latest session (ErrNotFound
// when it has none).
func (s *Store) LatestTroubleshoot(ctx context.Context, deploymentID int64) (Troubleshoot, error) {
	return scanTroubleshoot(s.db.R.QueryRowContext(ctx, `SELECT `+troubleshootCols+` FROM deploy_troubleshoots
		WHERE deployment_id = ? ORDER BY id DESC LIMIT 1`, deploymentID))
}

// SaveTroubleshootLog stores the diagnostics run so far.
func (s *Store) SaveTroubleshootLog(ctx context.Context, id int64, log string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE deploy_troubleshoots SET log = ? WHERE id = ?`, log, id)
	return err
}

// FinishTroubleshoot ends a running session with its outcome and usage.
// An ended session is left alone (ErrNotFound).
func (s *Store) FinishTroubleshoot(ctx context.Context, t Troubleshoot) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deploy_troubleshoots SET status = ?, report = ?, log = ?, error = ?,
			model = ?, input_tokens = ?, cache_read_tokens = ?, cache_write_tokens = ?, output_tokens = ?, finished_at = ?
		WHERE id = ? AND status = ?`,
		t.Status, t.Report, t.Log, t.Error, t.Model, t.Input, t.CacheRead, t.CacheWrite, t.Output, s.now(),
		t.ID, TroubleshootRunning)
	if err != nil {
		return err
	}
	return affected(res)
}

// FailRunningTroubleshoots fails the sessions a restart interrupted.
func (s *Store) FailRunningTroubleshoots(ctx context.Context, msg string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deploy_troubleshoots SET status = ?, error = ?, finished_at = ? WHERE status = ?`,
		TroubleshootFailed, msg, s.now(), TroubleshootRunning)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
