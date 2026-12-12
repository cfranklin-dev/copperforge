package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestCommitStepsMigrationKeepsData applies migration 0007 (issue #19), which
// rebuilds workflow_steps, to a database that already has steps, runs and
// variables, as an upgraded installation does.
func TestCommitStepsMigrationKeepsData(t *testing.T) {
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
		if m.version >= 7 {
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
		`INSERT INTO projects (id, name, default_branch, created_at, updated_at) VALUES (1, 'Shop', 'main', ?1, ?1)`,
		`INSERT INTO agents (id, name, model, effort, max_tokens, created_at, updated_at) VALUES (7, 'Dev', 'claude-opus-5-5', 'high', 4000, ?1, ?1)`,
		`INSERT INTO workflows (id, project_id, name, webhook_token, created_at, updated_at) VALUES (3, 1, 'Flow', 'tok', ?1, ?1)`,
		`INSERT INTO workflow_steps (id, workflow_id, position, name, agent_id, prompt_template, requires_approval, condition, repo_access, created_at, updated_at)
			VALUES (11, 3, 1, 'Plan', 7, '{{.Input}}', 1, 'true', 'read', ?1, ?1)`,
		`INSERT INTO workflow_variables (workflow_id, position, name, created_at, updated_at) VALUES (3, 1, 'mode', ?1, ?1)`,
	} {
		if _, err := w.ExecContext(ctx, q, now); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	if err := Migrate(ctx, w); err != nil {
		t.Fatal(err)
	}
	var kind, tpl, cond, access string
	var agentID int64
	var approval bool
	if err := w.QueryRowContext(ctx, `SELECT kind, agent_id, prompt_template, requires_approval, condition, repo_access
		FROM workflow_steps WHERE id = 11 AND workflow_id = 3 AND position = 1 AND name = 'Plan'`).
		Scan(&kind, &agentID, &tpl, &approval, &cond, &access); err != nil {
		t.Fatalf("step lost: %v", err)
	}
	if kind != "agent" || agentID != 7 || tpl != "{{.Input}}" || !approval || cond != "true" || access != "read" {
		t.Fatalf("step = %s %d %q %v %q %q", kind, agentID, tpl, approval, cond, access)
	}
	rows, err := w.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("foreign key violations after the migration")
	}
	rows.Close()
	// The rebuilt table still enforces its foreign keys and indexes.
	if _, err := w.ExecContext(ctx, `DELETE FROM agents WHERE id = 7`); err == nil {
		t.Fatal("an agent in use could be deleted")
	}
	if _, err := w.ExecContext(ctx, `DELETE FROM workflows WHERE id = 3`); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = w.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflow_steps`).Scan(&n)
	if n != 0 {
		t.Fatal("steps did not cascade with their workflow")
	}
	var idx int
	_ = w.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('workflow_steps_workflow_id', 'workflow_steps_agent_id')`).Scan(&idx)
	if idx != 2 {
		t.Fatalf("%d indexes", idx)
	}
}
