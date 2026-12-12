package store

import (
	"context"
	"time"
)

// Managed PostgreSQL backups (issue #127): every night each environment's
// database is dumped on its node (the dumps stay there); db_backups keeps
// the result of the last run per project and environment, so a restart
// neither repeats nor skips a night.

// DBBackup is the last nightly backup of a project's database in one
// environment.
type DBBackup struct {
	ProjectID int64
	Env       string // EnvProd or EnvDev
	NodeID    int64  // the node it ran on
	At        time.Time
	Error     string // "" = it succeeded
	Detail    string // what the node reported (the saved file)
}

// OK reports whether the backup succeeded.
func (b DBBackup) OK() bool { return b.Error == "" }

const dbBackupCols = `project_id, env, node_id, at, error, detail`

func scanDBBackup(sc interface{ Scan(...any) error }) (DBBackup, error) {
	var b DBBackup
	err := sc.Scan(&b.ProjectID, &b.Env, &b.NodeID, &b.At, &b.Error, &b.Detail)
	return b, mapErr(err)
}

// GetDBBackup returns the last nightly backup of a project's database in
// an environment, or ErrNotFound.
func (s *Store) GetDBBackup(ctx context.Context, projectID int64, env string) (DBBackup, error) {
	return scanDBBackup(s.db.R.QueryRowContext(ctx, `SELECT `+dbBackupCols+` FROM db_backups WHERE project_id = ? AND env = ?`, projectID, env))
}

// ListDBBackups returns the last nightly backups of a project's databases
// by environment.
func (s *Store) ListDBBackups(ctx context.Context, projectID int64) (map[string]DBBackup, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+dbBackupCols+` FROM db_backups WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]DBBackup{}
	for rows.Next() {
		b, err := scanDBBackup(rows)
		if err != nil {
			return nil, err
		}
		out[b.Env] = b
	}
	return out, rows.Err()
}

// RecordDBBackup stores the result of a nightly backup (replacing the
// previous one of that project and environment). A zero At is now.
func (s *Store) RecordDBBackup(ctx context.Context, b DBBackup) error {
	at := b.At
	if at.IsZero() {
		at = s.now()
	}
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO db_backups (project_id, env, node_id, at, error, detail) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (project_id, env) DO UPDATE SET node_id = excluded.node_id, at = excluded.at, error = excluded.error, detail = excluded.detail`,
		b.ProjectID, b.Env, b.NodeID, at.UTC(), b.Error, b.Detail)
	return mapErr(err)
}

// DatabaseProject is a project whose deployments run the managed database.
type DatabaseProject struct {
	ProjectID   int64
	ProjectName string
	DeployDir   string // as saved ("" = derived from the project name)
	ProdNodeID  int64
	DevNodeID   int64
	DBMajor     int
}

// NodeFor is the node of an environment (0 = none).
func (p DatabaseProject) NodeFor(env string) int64 {
	if env == EnvDev {
		return p.DevNodeID
	}
	return p.ProdNodeID
}

// DatabaseProjects lists the projects with the managed database on: the
// single-container type on nodes, with the database turned on.
func (s *Store) DatabaseProjects(ctx context.Context) ([]DatabaseProject, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT d.project_id, p.name, d.deploy_dir, COALESCE(d.prod_node_id, 0), COALESCE(d.dev_node_id, 0), d.db_major
		FROM project_deployments d JOIN projects p ON p.id = d.project_id
		WHERE d.db_enabled = 1 AND d.kind IN (?, ?) AND d.target = ? ORDER BY d.project_id`, DeployContainer, DeployCompose, TargetNode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DatabaseProject
	for rows.Next() {
		var p DatabaseProject
		if err := rows.Scan(&p.ProjectID, &p.ProjectName, &p.DeployDir, &p.ProdNodeID, &p.DevNodeID, &p.DBMajor); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
