package store

import (
	"context"
	"database/sql"
	"time"
)

// Settings for the API balance tracker (issue #67): the credit balance an
// admin entered (US dollars) and when, so spend is counted from then on.
const (
	SettingCreditBalance   = "credit_balance_usd"
	SettingCreditBalanceAt = "credit_balance_at" // RFC 3339, UTC
)

// ModelUsage is the token usage of one model (and API: batch or not).
type ModelUsage struct {
	Model                                string
	Batch                                bool
	Input, CacheRead, CacheWrite, Output int64
}

// UsageSince totals the tokens used since t by workflow steps (child runs
// included, each step counted once) and chat replies, per model. Steps are
// counted by the model that served them, falling back to the requested one.
// Ticket interpreter calls (issue #106), ticket scope checks and drafted
// scope changes (issue #176), commit summaries (issue #107,
// dated by their last attempt), deployment security reviews (issue #111)
// deployment troubleshooting (issue #114) and new-project planner calls
// (issue #125) are included.
func (s *Store) UsageSince(ctx context.Context, t time.Time) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT model, batch, SUM(i), SUM(cr), SUM(cw), SUM(o) FROM (
			SELECT CASE WHEN served_model != '' THEN served_model ELSE model END AS model, batch,
				input_tokens AS i, cache_read_tokens AS cr, cache_write_tokens AS cw, output_tokens AS o
			FROM run_steps WHERE COALESCE(finished_at, started_at) >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, batch, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM run_spend WHERE spent_at >= ?
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM chat_messages WHERE role = 'assistant' AND created_at >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM ticket_questions WHERE created_at >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM commit_summaries WHERE updated_at >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM deployments WHERE created_at >= ? AND model != ''
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM deploy_troubleshoots WHERE created_at >= ? AND model != ''
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM project_plans WHERE created_at >= ? AND model != ''
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM ticket_scope WHERE created_at >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
			UNION ALL
			SELECT model, 0, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM scope_changes WHERE drafted_at >= ?
				AND input_tokens + cache_read_tokens + cache_write_tokens + output_tokens > 0
		) GROUP BY model, batch ORDER BY model, batch`, t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC(), t.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelUsage
	for rows.Next() {
		var u ModelUsage
		if err := rows.Scan(&u.Model, &u.Batch, &u.Input, &u.CacheRead, &u.CacheWrite, &u.Output); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// scanUsage reads (model, batch, input, cache read, cache write, output) rows.
func scanUsage(rows *sql.Rows) ([]ModelUsage, error) {
	defer rows.Close()
	var out []ModelUsage
	for rows.Next() {
		var u ModelUsage
		if err := rows.Scan(&u.Model, &u.Batch, &u.Input, &u.CacheRead, &u.CacheWrite, &u.Output); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// runSpendRows is every priced token use of runs: current step counters plus
// the attempts Retry discarded (run_spend), with the run and a time.
const runSpendRows = `SELECT st.run_id AS run_id, CASE WHEN st.served_model != '' THEN st.served_model ELSE st.model END AS m, st.batch AS batch,
		st.input_tokens AS i, st.cache_read_tokens AS cr, st.cache_write_tokens AS cw, st.output_tokens AS o,
		COALESCE(st.finished_at, st.started_at) AS at
	FROM run_steps st
	UNION ALL
	SELECT run_id, model, batch, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, spent_at FROM run_spend`

const usageSums = `SELECT u.m, u.batch, SUM(u.i), SUM(u.cr), SUM(u.cw), SUM(u.o)`

// RunUsage totals the tokens a run and its sub-workflow runs used, per
// model, retried attempts included (issue #92).
func (s *Store) RunUsage(ctx context.Context, runID int64) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, usageSums+` FROM (`+runSpendRows+`) u JOIN runs r ON r.id = u.run_id
		WHERE (r.id = ? OR r.parent_run_id = ?)
		GROUP BY u.m, u.batch HAVING SUM(u.i + u.cr + u.cw + u.o) > 0 ORDER BY u.m, u.batch`, runID, runID)
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}

// ProjectUsageSince totals the tokens a project's runs used since t, per
// model, retried attempts included (issue #92).
func (s *Store) ProjectUsageSince(ctx context.Context, projectID int64, t time.Time) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, usageSums+` FROM (`+runSpendRows+`) u JOIN runs r ON r.id = u.run_id
		JOIN workflows w ON w.id = r.workflow_id
		WHERE w.project_id = ? AND u.at >= ?
		GROUP BY u.m, u.batch HAVING SUM(u.i + u.cr + u.cw + u.o) > 0 ORDER BY u.m, u.batch`,
		projectID, t.UTC())
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}
