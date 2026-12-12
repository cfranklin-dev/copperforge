package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestRevertBuiltinAgentsAndGlobalWorkflows applies migration 0043 (the
// revert of issues #117 and #118) to a database the overhaul had already
// changed: the added columns and tables are gone, the rows are kept.
// Migration 0044 (issue #122) adds agents.builtin and the workflows'
// global_key and disabled columns back, empty: rows marked by the reverted
// overhaul are not built-in or global any more.
func TestRevertBuiltinAgentsAndGlobalWorkflows(t *testing.T) {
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
		if m.version >= 43 {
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
		`INSERT INTO agents (id, name, model, effort, max_tokens, system_prompt, builtin, capacity, model_large, created_at, updated_at) VALUES (2, 'Coder', 'm', 'low', 1000, '', 'coder', 2, 'l', ?1, ?1)`,
		`INSERT INTO agents (id, name, model, effort, max_tokens, system_prompt, retired, created_at, updated_at) VALUES (3, 'Planner', 'm', 'low', 1000, '', 1, ?1, ?1)`,
		`INSERT INTO workflows (id, project_id, name, webhook_token, global_key, disabled, created_at, updated_at) VALUES (4, 1, 'Bug fix', 'tok', 'bugfix', 1, ?1, ?1)`,
		`INSERT INTO workflow_steps (workflow_id, position, name, agent_id, prompt_template, created_at, updated_at) VALUES (4, 1, 'Code', 2, 'x', ?1, ?1)`,
		`INSERT INTO runs (id, workflow_id, trigger, input, status, created_at, scope) VALUES (5, 4, 'manual', 'x', 'succeeded', ?1, 'large')`,
		`INSERT INTO run_steps (id, run_id, position, name, agent_name, model, effort, max_tokens, prompt_template, status, agent_key, review_hold) VALUES (6, 5, 1, 'Code', 'Coder', 'm', 'low', 1, '', 'succeeded', 'coder', 1)`,
		`INSERT INTO tickets (id, project_id, title, body, type, priority, status, created_at, updated_at) VALUES (7, 1, 'Broken', '', 'bug', 'high', 'open', ?1, ?1)`,
		`INSERT INTO ticket_triage (ticket_id, project_id, created_at) VALUES (7, 1, ?1)`,
		`INSERT INTO expert_usage (project_id, kind, model, created_at) VALUES (1, 'triage', 'm', ?1)`,
		`INSERT INTO settings (key, value, updated_at) VALUES ('agents_overhaul_v1', 'true', ?1), ('quick_workflows_v2', 'true', ?1), ('seeded_designer', 'true', ?1)`,
	} {
		if _, err := w.ExecContext(ctx, q, now); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := Migrate(ctx, w); err != nil {
		t.Fatal(err)
	}
	gone := map[string][]string{
		"agents":    {"retired", "capacity", "model_large"},
		"runs":      {"scope"},
		"run_steps": {"agent_key", "review_hold"},
	}
	for table, cols := range gone {
		for _, c := range cols {
			var n int
			if err := w.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, c).Scan(&n); err != nil || n != 0 {
				t.Errorf("%s.%s still there (%d, %v)", table, c, n, err)
			}
		}
	}
	for _, name := range []string{"ticket_triage", "expert_usage"} {
		var n int
		if err := w.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE name = ?`, name).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s still there (%d, %v)", name, n, err)
		}
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM agents`:                            2,
		`SELECT COUNT(*) FROM workflows`:                         1,
		`SELECT COUNT(*) FROM workflow_steps WHERE agent_id = 2`: 1,
		`SELECT COUNT(*) FROM runs`:                              1,
		`SELECT COUNT(*) FROM run_steps`:                         1,
		`SELECT COUNT(*) FROM tickets`:                           1,
		`SELECT COUNT(*) FROM settings WHERE key IN ('agents_overhaul_v1', 'quick_workflows_v2')`: 0,
		`SELECT COUNT(*) FROM settings WHERE key = 'seeded_designer'`:                             1,
		`SELECT COUNT(*) FROM agents WHERE builtin <> ''`:                                         0,
		`SELECT COUNT(*) FROM workflows WHERE global_key <> '' OR disabled <> 0`:                  0,
	} {
		var n int
		if err := w.QueryRowContext(ctx, q).Scan(&n); err != nil || n != want {
			t.Errorf("%s = %d (%v), want %d", q, n, err, want)
		}
	}
}
