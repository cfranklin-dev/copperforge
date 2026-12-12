package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestTicketCommitsBackfill applies migration 0042 (issue #120) to a
// database with ticket runs that already committed and merged: their
// commits are linked to the ticket, a manual run's are not.
func TestTicketCommitsBackfill(t *testing.T) {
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
		if m.version >= 42 {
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
		`INSERT INTO workflows (id, project_id, name, webhook_token, created_at, updated_at) VALUES (3, 1, 'Flow', 'tok', ?1, ?1)`,
		`INSERT INTO tickets (id, project_id, title, body, type, priority, status, created_at, updated_at) VALUES (5, 1, 'Broken', '', 'bug', 'high', 'closed', ?1, ?1)`,
		`INSERT INTO runs (id, workflow_id, trigger, input, status, created_at, ticket_id, merge_commit) VALUES (8, 3, 'ticket', 'x', 'succeeded', ?1, 5, 'mmmm')`,
		`INSERT INTO runs (id, workflow_id, trigger, input, status, created_at) VALUES (9, 3, 'manual', 'y', 'succeeded', ?1)`,
		`INSERT INTO run_steps (id, run_id, position, name, agent_name, model, effort, max_tokens, prompt_template, status) VALUES (21, 8, 1, 'Code', 'Coder', 'm', 'low', 1, '', 'succeeded')`,
		`INSERT INTO run_steps (id, run_id, position, name, agent_name, model, effort, max_tokens, prompt_template, status) VALUES (22, 9, 1, 'Code', 'Coder', 'm', 'low', 1, '', 'succeeded')`,
		`INSERT INTO run_changes (run_id, run_step_id, path, commit_hash, created_at) VALUES (8, 21, 'a.go', 'cccc', ?1)`,
		`INSERT INTO run_changes (run_id, run_step_id, path, commit_hash, created_at) VALUES (8, 21, 'b.go', 'cccc', ?1)`,
		`INSERT INTO run_changes (run_id, run_step_id, path, commit_hash, created_at) VALUES (8, 21, 'c.go', '', ?1)`,
		`INSERT INTO run_changes (run_id, run_step_id, path, commit_hash, created_at) VALUES (9, 22, 'd.go', 'dddd', ?1)`,
	} {
		if _, err := w.ExecContext(ctx, q, now); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := Migrate(ctx, w); err != nil {
		t.Fatal(err)
	}
	rows, err := w.QueryContext(ctx, `SELECT ticket_id, project_id, run_id, commit_hash, kind FROM ticket_commits ORDER BY kind`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var tid, pid, rid int64
		var hash, kind string
		if err := rows.Scan(&tid, &pid, &rid, &hash, &kind); err != nil {
			t.Fatal(err)
		}
		if tid != 5 || pid != 1 || rid != 8 {
			t.Fatalf("row: %d %d %d", tid, pid, rid)
		}
		got = append(got, kind+":"+hash)
	}
	if len(got) != 2 || got[0] != "commit:cccc" || got[1] != "merge:mmmm" {
		t.Fatalf("ticket commits = %v", got)
	}
}
