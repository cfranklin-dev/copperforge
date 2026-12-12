package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

// RunChange is a repository file written or deleted by a step's tools
// (issue #23). Changes stay pending until a commit records CommitHash.
type RunChange struct {
	ID         int64
	RunID      int64
	RunStepID  int64
	StepName   string
	Path       string
	Content    string
	Deleted    bool
	CommitHash string
	CreatedAt  time.Time
}

// Binary reports whether the content is not text (a downloaded file, issue
// #154), so it is never shown or given to a model.
func (c RunChange) Binary() bool {
	return !utf8.ValidString(c.Content) || strings.IndexByte(c.Content, 0) >= 0
}

// MaxPendingPaths caps the distinct files a run may have pending.
const MaxPendingPaths = 200

// ErrTooManyChanges is returned when a run would exceed MaxPendingPaths.
var ErrTooManyChanges = errors.New("too many changed files in this run")

// AddRunChange records a pending write (or deletion) of path by a step.
func (s *Store) AddRunChange(ctx context.Context, runID, stepID int64, path, content string, deleted bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT path) FROM run_changes
			WHERE run_id = ? AND commit_hash = '' AND dropped = 0 AND path <> ?`, runID, path).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPendingPaths {
			return ErrTooManyChanges
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO run_changes (run_id, run_step_id, path, content, deleted, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, runID, stepID, path, content, boolInt(deleted), s.now())
		return err
	})
}

const runChangeSelect = `SELECT c.id, c.run_id, c.run_step_id, s.name, c.path, c.content, c.deleted, c.commit_hash, c.created_at
	FROM run_changes c JOIN run_steps s ON s.id = c.run_step_id`

func scanRunChanges(rows *sql.Rows) ([]RunChange, error) {
	defer rows.Close()
	var out []RunChange
	for rows.Next() {
		var c RunChange
		if err := rows.Scan(&c.ID, &c.RunID, &c.RunStepID, &c.StepName, &c.Path, &c.Content, &c.Deleted, &c.CommitHash, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PendingChanges returns the uncommitted state of each changed path (the
// latest change per path), sorted by path.
func (s *Store) PendingChanges(ctx context.Context, runID int64) ([]RunChange, error) {
	rows, err := s.db.R.QueryContext(ctx, runChangeSelect+` WHERE c.id IN (
		SELECT MAX(id) FROM run_changes WHERE run_id = ? AND commit_hash = '' AND dropped = 0 GROUP BY path)
		ORDER BY c.path`, runID)
	if err != nil {
		return nil, err
	}
	return scanRunChanges(rows)
}

// CommittedChanges returns the final state of each path per commit, in
// commit order.
func (s *Store) CommittedChanges(ctx context.Context, runID int64) ([]RunChange, error) {
	rows, err := s.db.R.QueryContext(ctx, runChangeSelect+` WHERE c.id IN (
		SELECT MAX(id) FROM run_changes WHERE run_id = ? AND commit_hash <> '' GROUP BY commit_hash, path)
		ORDER BY c.id`, runID)
	if err != nil {
		return nil, err
	}
	return scanRunChanges(rows)
}

// SetRunRepoBase pins the commit tools read from before the run branch exists.
func (s *Store) SetRunRepoBase(ctx context.Context, runID int64, commit string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE runs SET repo_base = ? WHERE id = ? AND repo_base = ''`, commit, runID)
	return err
}

// MarkChangesCommitted records that the run's pending changes up to and
// including change upTo were committed as commit.
func (s *Store) MarkChangesCommitted(ctx context.Context, runID, upTo int64, commit string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_changes SET commit_hash = ? WHERE run_id = ? AND commit_hash = '' AND dropped = 0 AND id <= ?`,
		commit, runID, upTo)
	return err
}

// DropPendingChange discards a run's pending change of path (issue #93), so
// a commit step commits the remaining changes only and later steps read the
// base version again. It is allowed only while the run waits for approval
// (else ErrInvalidState).
func (s *Store) DropPendingChange(ctx context.Context, runID int64, path string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM runs WHERE id = ?`, runID).Scan(&status); err != nil {
			return mapErr(err)
		}
		if status != RunAwaitingApproval {
			return ErrInvalidState
		}
		res, err := tx.ExecContext(ctx, `UPDATE run_changes SET dropped = 1 WHERE run_id = ? AND path = ? AND commit_hash = '' AND dropped = 0`,
			runID, path)
		if err != nil {
			return err
		}
		return affected(res)
	})
}

// DroppedChanges returns the paths whose pending changes were dropped and
// not written again since, sorted.
func (s *Store) DroppedChanges(ctx context.Context, runID int64) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT path FROM run_changes d WHERE run_id = ? AND dropped = 1 AND commit_hash = ''
		AND NOT EXISTS (SELECT 1 FROM run_changes n WHERE n.run_id = d.run_id AND n.path = d.path AND n.dropped = 0 AND n.id > d.id)
		ORDER BY path`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
