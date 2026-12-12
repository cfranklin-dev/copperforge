package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RecordProjectPlan stores the token usage of one new-project planner call
// (issue #125); the project does not exist yet, so only its name is kept.
// The usage counts towards the API balance (UsageSince).
func (s *Store) RecordProjectPlan(ctx context.Context, projectName string, u ModelUsage) error {
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO project_plans (project_name, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, projectName, u.Model, u.Input, u.CacheRead, u.CacheWrite, u.Output, s.now())
	return err
}

// SetPortalMembers makes exactly the given portal users (non-administrator
// users) members of the project (issue #125); memberships of other portal
// users in it are removed. Unknown IDs and administrators are ignored.
func (s *Store) SetPortalMembers(ctx context.Context, projectID int64, userIDs []int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_members WHERE project_id = ?
			AND user_id IN (SELECT id FROM users WHERE is_admin = 0)`, projectID); err != nil {
			return err
		}
		if len(userIDs) == 0 {
			return nil
		}
		args := []any{projectID}
		marks := make([]string, len(userIDs))
		for i, id := range userIDs {
			marks[i] = "?"
			args = append(args, id)
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT OR IGNORE INTO project_members (project_id, user_id)
			SELECT ?, id FROM users WHERE is_admin = 0 AND id IN (%s)`, strings.Join(marks, ",")), args...)
		return err
	})
}
