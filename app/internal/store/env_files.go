package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"copperforge/internal/dotenv"
)

// EnvFile is the .env of a project's dev or prod app (issue #183). Its
// content is secret: never log it, or put it into a prompt, an event or an
// MCP result.
type EnvFile struct {
	ProjectID      int64
	Env            string // EnvProd or EnvDev
	Content        string
	Version        int64 // counts saves
	AppliedVersion int64 // the version the app on AppliedNodeID has (0 = none)
	AppliedNodeID  int64
	AppliedAt      *time.Time
	UpdatedAt      time.Time
}

// AppliedOn reports whether the app on the node has the saved version.
func (f EnvFile) AppliedOn(nodeID int64) bool {
	return f.AppliedVersion == f.Version && f.AppliedNodeID == nodeID
}

// GetEnvFile returns an environment's saved .env, or ErrNotFound while
// Copperforge does not manage it.
func (s *Store) GetEnvFile(ctx context.Context, projectID int64, env string) (EnvFile, error) {
	f := EnvFile{ProjectID: projectID, Env: env}
	err := s.db.R.QueryRowContext(ctx, `SELECT content, version, applied_version, applied_node_id, applied_at, updated_at
		FROM project_env_files WHERE project_id = ? AND env = ?`, projectID, env).
		Scan(&f.Content, &f.Version, &f.AppliedVersion, &f.AppliedNodeID, &f.AppliedAt, &f.UpdatedAt)
	return f, mapErr(err)
}

// UpdateEnvFile replaces an environment's .env with what edit makes of the
// saved one ("" when there is none) in one transaction, so two edits never
// lose each other's changes. An error of edit changes nothing.
func (s *Store) UpdateEnvFile(ctx context.Context, projectID int64, env string, edit func(old EnvFile) (string, error)) error {
	if env != EnvProd && env != EnvDev {
		return ErrNotFound
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM projects WHERE id = ?`, projectID).Scan(&id); err != nil {
			return mapErr(err)
		}
		old := EnvFile{ProjectID: projectID, Env: env}
		err := tx.QueryRowContext(ctx, `SELECT content, version FROM project_env_files WHERE project_id = ? AND env = ?`, projectID, env).
			Scan(&old.Content, &old.Version)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		content, err := edit(old)
		if err != nil {
			return err
		}
		if _, err := dotenv.Parse(content); err != nil {
			return err
		}
		if old.Version > 0 && content == old.Content {
			return nil
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO project_env_files (project_id, env, content, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (project_id, env) DO UPDATE SET content = excluded.content, version = version + 1, updated_at = excluded.updated_at`,
			projectID, env, content, s.now())
		return err
	})
}

// MarkEnvApplied records that the app on a node runs with a version.
func (s *Store) MarkEnvApplied(ctx context.Context, projectID int64, env string, version, nodeID int64) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE project_env_files SET applied_version = ?, applied_node_id = ?, applied_at = ?
		WHERE project_id = ? AND env = ?`, version, nodeID, s.now(), projectID, env)
	return err
}

// envSecrets returns the secret values of the saved .env files (all
// projects' when projectID is 0), for scrubbing.
func (s *Store) envSecrets(ctx context.Context, projectID int64) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT content FROM project_env_files WHERE ? = 0 OR project_id = ?`, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var content string
		if err := rows.Scan(&content); err != nil {
			return nil, err
		}
		out = append(out, dotenv.Secrets(content)...)
	}
	return out, rows.Err()
}

// SwapEnvExampleNames saves the variable names of the project's example
// .env files and returns the ones saved before (issue #185).
func (s *Store) SwapEnvExampleNames(ctx context.Context, projectID int64, names []string) ([]string, error) {
	var old string
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT env_example_names FROM projects WHERE id = ?`, projectID).Scan(&old); err != nil {
			return mapErr(err)
		}
		now := strings.Join(names, " ")
		if now == old {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE projects SET env_example_names = ? WHERE id = ?`, now, projectID)
		return err
	})
	return strings.Fields(old), err
}
