package store

import (
	"context"
	"time"
)

// Everything that waits for an administrator's decision (issue #194): the
// Approvals needed page, the dashboard and the Projects list.

// Approval kinds.
const (
	ApprovalRun         = "run"          // a run paused at an approval gate
	ApprovalDeployment  = "deployment"   // the newest deployment to an environment, blocked by its review
	ApprovalTicketScope = "ticket_scope" // a ticket that goes against the project context
	ApprovalScopeChange = "scope_change" // a drafted change to the project context
	ApprovalTemplate    = "template"     // a proposed container template
	ApprovalImport      = "import"       // an import waiting for its next step
	ApprovalReconcile   = "reconcile"    // a reconcile waiting for its next step
	ApprovalNode        = "node"         // an enrolled node
)

// Approval is one thing waiting for an administrator.
type Approval struct {
	Kind        string
	ID          int64 // the run, deployment, ticket, scope change, proposal or node
	ProjectID   int64 // 0 for nodes
	ProjectName string
	Title       string
	Since       time.Time
}

// locked projects decide their proposals and trial deployments on the
// import or reconcile page, so those are not listed twice.
const notImporting = ` AND NOT EXISTS (SELECT 1 FROM project_imports i WHERE i.project_id = p.id AND i.locked = 1)`

// pendingApprovals are the queries behind PendingApprovals; each selects
// kind, ID, project ID, project name, title and time. They stay separate
// because a UNION loses the time column's type.
var pendingApprovals = []string{
	`SELECT 'run', r.id, p.id, p.name, w.name, r.created_at
		FROM runs r JOIN workflows w ON w.id = r.workflow_id JOIN projects p ON p.id = w.project_id
		WHERE r.status = 'awaiting_approval'`,
	`SELECT 'deployment', d.id, p.id, p.name, CASE d.env WHEN 'dev' THEN 'dev' ELSE 'production' END, d.created_at
		FROM deployments d JOIN projects p ON p.id = d.project_id
		WHERE d.status = 'blocked' AND d.id = (SELECT MAX(x.id) FROM deployments x WHERE x.project_id = d.project_id AND x.env = d.env)` + notImporting,
	`SELECT 'ticket_scope', t.id, p.id, p.name, t.title, sc.created_at
		FROM tickets t JOIN projects p ON p.id = t.project_id JOIN ticket_scope sc ON sc.ticket_id = t.id
		WHERE sc.state = 'pending' AND t.status IN ('open', 'in_progress')
		AND sc.round = (SELECT MAX(x.round) FROM ticket_scope x WHERE x.ticket_id = t.id)`,
	`SELECT 'scope_change', c.id, p.id, p.name, c.note, c.created_at
		FROM scope_changes c JOIN projects p ON p.id = c.project_id WHERE c.status = 'pending'`,
	`SELECT 'template', tp.id, p.id, p.name, tp.summary, tp.created_at
		FROM template_proposals tp JOIN projects p ON p.id = tp.project_id WHERE tp.status = 'pending'` + notImporting,
	// A rework phase ends when its run does; the page moves it on when opened.
	`SELECT CASE i.kind WHEN 'reconcile' THEN 'reconcile' ELSE 'import' END, p.id, p.id, p.name, i.phase, i.updated_at
		FROM project_imports i JOIN projects p ON p.id = i.project_id
		WHERE i.locked = 1 AND (i.phase IN ('connect', 'questions', 'ready', 'review', 'merged')
			OR i.phase = 'rework' AND EXISTS (SELECT 1 FROM runs r WHERE r.id = i.run_id AND r.status IN ('succeeded', 'failed', 'canceled')))`,
	`SELECT 'node', n.id, 0, '', n.name, n.updated_at FROM nodes n WHERE n.status = 'pending'`,
}

// PendingApprovals lists everything waiting for an administrator, by kind
// and oldest first; projectID 0 means every project.
func (s *Store) PendingApprovals(ctx context.Context, projectID int64) ([]Approval, error) {
	var out []Approval
	for _, q := range pendingApprovals {
		rows, err := s.db.R.QueryContext(ctx, q+` ORDER BY 6, 2`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a Approval
			if err := rows.Scan(&a.Kind, &a.ID, &a.ProjectID, &a.ProjectName, &a.Title, &a.Since); err != nil {
				rows.Close()
				return nil, err
			}
			if projectID == 0 || a.ProjectID == projectID {
				out = append(out, a)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}
