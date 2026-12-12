package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ErrInvalidTicketTrigger is returned for an unknown ticket type or a
// workflow that belongs to another project.
var ErrInvalidTicketTrigger = errors.New("invalid ticket trigger")

// TicketTrigger maps a ticket type to the workflow that starts when a ticket
// of that type is submitted for the project (issue #34).
type TicketTrigger struct {
	ProjectID    int64
	TicketType   string
	WorkflowID   int64
	WorkflowName string
}

// TicketTriggers returns a project's triggers keyed by ticket type.
func (s *Store) TicketTriggers(ctx context.Context, projectID int64) (map[string]TicketTrigger, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT t.project_id, t.ticket_type, t.workflow_id, w.name
		FROM ticket_triggers t JOIN workflows w ON w.id = t.workflow_id
		WHERE t.project_id = ? AND w.project_id = t.project_id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TicketTrigger{}
	for rows.Next() {
		var t TicketTrigger
		if err := rows.Scan(&t.ProjectID, &t.TicketType, &t.WorkflowID, &t.WorkflowName); err != nil {
			return nil, err
		}
		out[t.TicketType] = t
	}
	return out, rows.Err()
}

// TicketTriggerFor returns the trigger for one ticket type, or ErrNotFound.
// The workflow is re-checked to belong to the project.
func (s *Store) TicketTriggerFor(ctx context.Context, projectID int64, ticketType string) (TicketTrigger, error) {
	t := TicketTrigger{ProjectID: projectID, TicketType: ticketType}
	err := s.db.R.QueryRowContext(ctx, `SELECT t.workflow_id, w.name
		FROM ticket_triggers t JOIN workflows w ON w.id = t.workflow_id
		WHERE t.project_id = ? AND t.ticket_type = ? AND w.project_id = t.project_id`,
		projectID, ticketType).Scan(&t.WorkflowID, &t.WorkflowName)
	return t, mapErr(err)
}

// SetTicketTriggers replaces a project's triggers. workflows maps ticket
// types to workflow IDs; types left out (or mapped to 0) start nothing.
// Unknown types and workflows of other projects wrap ErrInvalidTicketTrigger.
func (s *Store) SetTicketTriggers(ctx context.Context, projectID int64, workflows map[string]int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ticket_triggers WHERE project_id = ?`, projectID); err != nil {
			return err
		}
		for _, typ := range TicketTypes {
			wid := workflows[typ]
			if wid == 0 {
				continue
			}
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflows WHERE id = ? AND project_id = ?`,
				wid, projectID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return fmt.Errorf("%w: workflow %d does not belong to this project", ErrInvalidTicketTrigger, wid)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_triggers (project_id, ticket_type, workflow_id)
				VALUES (?, ?, ?)`, projectID, typ, wid); err != nil {
				return mapErr(err)
			}
		}
		for typ := range workflows {
			if !ValidTicketType(typ) {
				return fmt.Errorf("%w: unknown ticket type %q", ErrInvalidTicketTrigger, typ)
			}
		}
		return nil
	})
}
