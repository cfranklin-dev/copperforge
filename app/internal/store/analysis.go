package store

import (
	"context"
	"database/sql"
)

// Analysis statuses of a project (Project.AnalysisStatus).
const (
	AnalysisRunning = "running"
	AnalysisDone    = "done"
	AnalysisFailed  = "failed"
)

// StartProjectAnalysis marks a project's analysis as running. It returns
// ErrConflict when one is already running and ErrNotFound for an unknown project.
func (s *Store) StartProjectAnalysis(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET analysis_status = ?, analysis_error = ''
		WHERE id = ? AND analysis_status != ?`, AnalysisRunning, id, AnalysisRunning)
	if err != nil {
		return mapErr(err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		if _, err := s.GetProject(ctx, id); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}

// FinishProjectAnalysis records a successful analysis: it replaces only the
// project's context (and fills an empty description), so concurrent edits to
// other fields are kept.
func (s *Store) FinishProjectAnalysis(ctx context.Context, id int64, projectContext, description string) error {
	// Accepted scope changes (issue #176) outlive a rewritten context.
	return s.tx(ctx, func(tx *sql.Tx) error {
		notes, err := acceptedNotes(ctx, tx, id)
		if err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE projects SET context = ?,
			description = CASE WHEN description = '' THEN ? ELSE description END,
			analysis_status = ?, analysis_error = '', analyzed_at = ?, updated_at = ? WHERE id = ?`,
			WithScopeNotes(projectContext, notes), description, AnalysisDone, now, now, id)
		if err != nil {
			return mapErr(err)
		}
		return affected(res)
	})
}

// FailProjectAnalysis records a failed analysis; the context is not touched.
func (s *Store) FailProjectAnalysis(ctx context.Context, id int64, reason string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET analysis_status = ?, analysis_error = ?, analyzed_at = ? WHERE id = ?`,
		AnalysisFailed, reason, s.now(), id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// FailRunningAnalyses marks analyses left running (by a restart) as failed.
func (s *Store) FailRunningAnalyses(ctx context.Context, reason string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET analysis_status = ?, analysis_error = ?, analyzed_at = ?
		WHERE analysis_status = ?`, AnalysisFailed, reason, s.now(), AnalysisRunning)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
