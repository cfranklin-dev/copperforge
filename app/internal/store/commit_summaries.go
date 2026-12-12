package store

import (
	"context"
	"time"
)

// CommitSummary is a cached model summary of a commit's diff (issue #107),
// one per project and commit. Summary is "" until an attempt succeeds;
// the token counters add up every attempt.
type CommitSummary struct {
	ProjectID int64
	Commit    string
	Summary   string
	Error     string // the last failed attempt's reason ("" after a success)
	ModelUsage
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Done reports whether the summary exists (an attempt succeeded).
func (c CommitSummary) Done() bool { return c.Summary != "" }

// GetCommitSummary returns the summary row for a commit of a project, or
// ErrNotFound when it was never requested.
func (s *Store) GetCommitSummary(ctx context.Context, projectID int64, commit string) (CommitSummary, error) {
	c := CommitSummary{ProjectID: projectID, Commit: commit}
	err := s.db.R.QueryRowContext(ctx, `SELECT summary, error, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
		created_at, updated_at FROM commit_summaries WHERE project_id = ? AND commit_hash = ?`, projectID, commit).Scan(
		&c.Summary, &c.Error, &c.Model, &c.Input, &c.CacheRead, &c.CacheWrite, &c.Output, &c.CreatedAt, &c.UpdatedAt)
	return c, mapErr(err)
}

// RecordCommitSummary stores one summary attempt for a commit: its tokens
// are added to the commit's totals, and Summary (on success) or Error (on
// failure) replaces the previous one. A success is never overwritten by a
// later failure.
func (s *Store) RecordCommitSummary(ctx context.Context, c CommitSummary) error {
	now := s.now()
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO commit_summaries
		(project_id, commit_hash, summary, error, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, commit_hash) DO UPDATE SET
			summary = CASE WHEN excluded.summary != '' THEN excluded.summary ELSE summary END,
			error = CASE WHEN excluded.summary != '' THEN '' WHEN summary != '' THEN error ELSE excluded.error END,
			model = CASE WHEN excluded.model != '' THEN excluded.model ELSE model END,
			input_tokens = input_tokens + excluded.input_tokens,
			cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens,
			output_tokens = output_tokens + excluded.output_tokens,
			updated_at = excluded.updated_at`,
		c.ProjectID, c.Commit, c.Summary, c.Error, c.Model, c.Input, c.CacheRead, c.CacheWrite, c.Output, now, now)
	return mapErr(err)
}

// ProjectCommitSummaryUsage totals the tokens of a project's commit
// summaries per model (issue #107). It is not run usage, so it is not part
// of the project's spend cap.
func (s *Store) ProjectCommitSummaryUsage(ctx context.Context, projectID int64) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT model, 0, SUM(input_tokens), SUM(cache_read_tokens), SUM(cache_write_tokens), SUM(output_tokens)
		FROM commit_summaries WHERE project_id = ?
		GROUP BY model HAVING SUM(input_tokens + cache_read_tokens + cache_write_tokens + output_tokens) > 0
		ORDER BY model`, projectID)
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}
