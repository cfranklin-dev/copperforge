package store

import (
	"context"
	"database/sql"
	"time"
)

// ActiveWork is a run of a project that is queued, running or paused, with
// the step (and agent) it is on (project Info & Status tab, issue #31).
type ActiveWork struct {
	RunID        int64
	WorkflowID   int64
	WorkflowName string
	RunStatus    string
	StepName     string // "" before the run has a current step
	StepKind     string
	StepStatus   string
	AgentName    string
	CreatedAt    time.Time
}

// ProjectActiveWork lists a project's active runs, oldest first.
func (s *Store) ProjectActiveWork(ctx context.Context, projectID int64) ([]ActiveWork, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, w.id, w.name, r.status,
		COALESCE(rs.name, ''), COALESCE(rs.kind, ''), COALESCE(rs.status, ''), COALESCE(rs.agent_name, ''), r.created_at
		FROM runs r JOIN workflows w ON w.id = r.workflow_id
		LEFT JOIN run_steps rs ON rs.id = (SELECT x.id FROM run_steps x WHERE x.run_id = r.id
			AND x.status IN ('pending', 'running', 'awaiting_approval') ORDER BY x.position LIMIT 1)
		WHERE w.project_id = ? AND r.status IN ('queued', 'running', 'awaiting_approval')
		ORDER BY r.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ActiveWork
	for rows.Next() {
		var a ActiveWork
		if err := rows.Scan(&a.RunID, &a.WorkflowID, &a.WorkflowName, &a.RunStatus, &a.StepName, &a.StepKind,
			&a.StepStatus, &a.AgentName, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ProjectAgents returns the names of the agents used by a project's
// workflow steps, ordered by name.
func (s *Store) ProjectAgents(ctx context.Context, projectID int64) ([]string, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT a.name FROM workflow_steps st
		JOIN workflows w ON w.id = st.workflow_id JOIN agents a ON a.id = st.agent_id
		WHERE w.project_id = ? ORDER BY a.name COLLATE NOCASE`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// TicketCounts returns a project's ticket count per status.
func (s *Store) TicketCounts(ctx context.Context, projectID int64) (map[string]int, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT status, COUNT(*) FROM tickets WHERE project_id = ? GROUP BY status`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

// WorkingAgent is an agent step running right now in one of a project's
// runs, including sub-workflow child runs (issue #63).
type WorkingAgent struct {
	RunID        int64
	ParentRunID  int64 // the run that started this child run, or 0
	WorkflowName string
	StepName     string
	AgentName    string
	Action       string // the latest action summary (issue #62), or ""
	StartedAt    *time.Time
}

// ProjectWorkingAgents lists the agent steps running in a project's runs,
// oldest first, each with its latest action summary.
func (s *Store) ProjectWorkingAgents(ctx context.Context, projectID int64) ([]WorkingAgent, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.id, COALESCE(r.parent_run_id, 0), w.name, rs.name, rs.agent_name, rs.actions, rs.started_at
		FROM run_steps rs JOIN runs r ON r.id = rs.run_id JOIN workflows w ON w.id = r.workflow_id
		WHERE w.project_id = ? AND r.status = 'running' AND rs.status = 'running' AND rs.kind = 'agent'
		ORDER BY rs.started_at, rs.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkingAgent
	for rows.Next() {
		var a WorkingAgent
		var started sql.NullTime
		if err := rows.Scan(&a.RunID, &a.ParentRunID, &a.WorkflowName, &a.StepName, &a.AgentName, &a.Action, &started); err != nil {
			return nil, err
		}
		a.StartedAt = nullTime(started)
		a.Action = RunStep{Actions: a.Action}.LatestAction()
		out = append(out, a)
	}
	return out, rows.Err()
}
