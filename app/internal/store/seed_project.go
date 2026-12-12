package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// SeedProjectOnce creates project p with workflow wf the first time it is
// called with flag (issue #70), and records flag so the project is never
// recreated after being deleted. Agent steps name their agent in AgentName;
// steps whose agent does not exist are left out. Nothing is created when a
// project with p's name already exists. It reports whether the project was
// created.
func (s *Store) SeedProjectOnce(ctx context.Context, flag string, p Project, wf Workflow, steps []Step) (bool, error) {
	created := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM settings WHERE key = ?`, flag).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, 'true', ?)`, flag, now); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE name = ?`, p.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO projects (name, repo_url, default_branch, description, context, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, p.Name, p.RepoURL, p.DefaultBranch, p.Description, p.Context, now, now)
		if err != nil {
			return err
		}
		if wf.ProjectID, err = res.LastInsertId(); err != nil {
			return err
		}
		var resolved []Step
		for _, st := range steps {
			if !st.NoModel() {
				err := tx.QueryRowContext(ctx, `SELECT id FROM agents WHERE name = ?`, strings.TrimSpace(st.AgentName)).Scan(&st.AgentID)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
			}
			resolved = append(resolved, st)
		}
		if _, err := s.insertWorkflow(ctx, tx, wf, resolved); err != nil {
			return err
		}
		created = true
		return nil
	})
	return created, mapErr(err)
}
