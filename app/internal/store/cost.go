package store

import (
	"context"
	"time"
)

// RunModelUsage is the token usage of one model (and API) by a top-level run
// and its sub-workflow runs, retried attempts included, with what the Cost
// tab shows about the run (issue #104). Calls counts the step attempts with
// any token usage.
type RunModelUsage struct {
	RunID        int64
	WorkflowID   int64
	WorkflowName string
	Trigger      string
	Status       string
	CreatedAt    time.Time
	TicketID     int64  // ticket that started the run; 0 = none (or deleted)
	TicketTitle  string // "" when TicketID is 0
	Calls        int64
	ModelUsage
}

// ProjectRunUsage lists the token usage of every run of a project, one row
// per top-level run and model (sub-workflow runs are counted on their
// parent), retried attempts included, so the rows add up to
// ProjectUsageSince from the zero time. Pricing and ranking happen in the
// caller, since the cost depends on the model (issue #104).
func (s *Store) ProjectRunUsage(ctx context.Context, projectID int64) ([]RunModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT root.id, w.id, w.name, root.trigger, root.status, root.created_at,
			COALESCE(root.ticket_id, 0), COALESCE(t.title, ''),
			SUM(CASE WHEN u.i + u.cr + u.cw + u.o > 0 THEN 1 ELSE 0 END),
			u.m, u.batch, SUM(u.i), SUM(u.cr), SUM(u.cw), SUM(u.o)
		FROM (`+runSpendRows+`) u
		JOIN runs r ON r.id = u.run_id
		JOIN runs root ON root.id = COALESCE(NULLIF(r.parent_run_id, 0), r.id)
		JOIN workflows w ON w.id = root.workflow_id
		LEFT JOIN tickets t ON t.id = root.ticket_id
		WHERE w.project_id = ?
		GROUP BY root.id, u.m, u.batch HAVING SUM(u.i + u.cr + u.cw + u.o) > 0
		ORDER BY root.id, u.m, u.batch`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunModelUsage
	for rows.Next() {
		var u RunModelUsage
		if err := rows.Scan(&u.RunID, &u.WorkflowID, &u.WorkflowName, &u.Trigger, &u.Status, &u.CreatedAt, &u.TicketID, &u.TicketTitle,
			&u.Calls, &u.Model, &u.Batch, &u.Input, &u.CacheRead, &u.CacheWrite, &u.Output); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// ProjectChatUsage totals the tokens of a project's chat (and former Plan tab)
// replies per model (issue #104). Chats are not runs, so this is not part of
// the project's spend cap.
func (s *Store) ProjectChatUsage(ctx context.Context, projectID int64) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT m.model, 0, SUM(m.input_tokens), SUM(m.cache_read_tokens), SUM(m.cache_write_tokens), SUM(m.output_tokens)
		FROM chat_messages m JOIN chats c ON c.id = m.chat_id
		WHERE c.project_id = ? AND m.role = 'assistant'
		GROUP BY m.model HAVING SUM(m.input_tokens + m.cache_read_tokens + m.cache_write_tokens + m.output_tokens) > 0
		ORDER BY m.model`, projectID)
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}
