package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestDeployBlockMediumMigration applies migration 0035 (issue #111) to a
// database with deployment settings: rows on the old default 'high' move to
// 'medium', other policies and every other column (secrets included) are
// kept, new rows default to 'medium', and the table still cascades with its
// project.
func TestDeployBlockMediumMigration(t *testing.T) {
	ctx := context.Background()
	w, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), "old.db"), true))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.SetMaxOpenConns(1)
	if _, err := w.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at DATETIME NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	migs, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migs {
		if m.version >= 35 {
			break
		}
		if _, err := w.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("%s: %v", m.name, err)
		}
		if _, err := w.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?, ?)`, m.version, m.name, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	for _, q := range []string{
		`INSERT INTO projects (id, name, default_branch, created_at, updated_at) VALUES (1, 'A', 'main', ?1, ?1), (2, 'B', 'main', ?1, ?1), (3, 'C', 'main', ?1, ?1)`,
		`INSERT INTO project_deployments (project_id, enabled, host, ssh_private_key, api_token, updated_at) VALUES (1, 1, 'h1', 'KEY', 'TOKEN', ?1)`,
		`INSERT INTO project_deployments (project_id, block_on, updated_at) VALUES (2, 'critical', ?1)`,
	} {
		if _, err := w.ExecContext(ctx, q, now); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var before string
	_ = w.QueryRowContext(ctx, `SELECT block_on FROM project_deployments WHERE project_id = 1`).Scan(&before)
	if before != "high" {
		t.Fatalf("0034 default = %q", before)
	}
	if err := Migrate(ctx, w); err != nil {
		t.Fatal(err)
	}
	var block, host, key, tok string
	var enabled bool
	if err := w.QueryRowContext(ctx, `SELECT block_on, enabled, host, ssh_private_key, api_token FROM project_deployments WHERE project_id = 1`).
		Scan(&block, &enabled, &host, &key, &tok); err != nil {
		t.Fatal(err)
	}
	if block != "medium" || !enabled || host != "h1" || key != "KEY" || tok != "TOKEN" {
		t.Fatalf("row 1 = %s %v %s %s %s", block, enabled, host, key, tok)
	}
	if err := w.QueryRowContext(ctx, `SELECT block_on FROM project_deployments WHERE project_id = 2`).Scan(&block); err != nil || block != "critical" {
		t.Fatalf("row 2 = %q %v", block, err)
	}
	if _, err := w.ExecContext(ctx, `INSERT INTO project_deployments (project_id, updated_at) VALUES (3, ?)`, now); err != nil {
		t.Fatal(err)
	}
	if err := w.QueryRowContext(ctx, `SELECT block_on FROM project_deployments WHERE project_id = 3`).Scan(&block); err != nil || block != "medium" {
		t.Fatalf("new row default = %q %v", block, err)
	}
	if _, err := w.ExecContext(ctx, `DELETE FROM projects WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = w.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_deployments WHERE project_id = 1`).Scan(&n)
	if n != 0 {
		t.Fatal("settings survived their project")
	}
}
