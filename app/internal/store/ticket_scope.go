package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Ticket scope checks and scope changes (issue #176). A ticket that goes
// against the project context waits for an administrator before its workflow
// starts; an approved one leads to a scope change, whose accepted note is
// part of the project context from then on.

// Ticket scope states.
const (
	ScopeOK       = "ok"       // fits the project context
	ScopePending  = "pending"  // waits for an administrator
	ScopeApproved = "approved" // an administrator approved the scope change
	ScopeDeclined = "declined" // an administrator declined it
)

// TicketScope is the scope check of a ticket. Reason is model output over
// untrusted ticket text and the confidential context: administrators only.
type TicketScope struct {
	TicketID  int64
	Round     int // 0 = the ticket itself, N = its Nth follow-up (issue #190)
	State     string
	Failed    bool // the check could not be made; Reason says why
	Reason    string
	CreatedAt time.Time
	DecidedAt *time.Time
	ModelUsage
}

// AddTicketScope records the scope check of a ticket's round; a second one
// wraps ErrConflict.
func (s *Store) AddTicketScope(ctx context.Context, c TicketScope) error {
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO ticket_scope
		(ticket_id, round, state, failed, reason, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.TicketID, c.Round, c.State, boolInt(c.Failed), c.Reason, c.Model, c.Input, c.CacheRead, c.CacheWrite, c.Output, s.now())
	return mapErr(err)
}

// GetTicketScope returns a ticket's latest scope check that needed an
// administrator, else the latest one, or ErrNotFound. Ticket.Scope is the
// state of the latest one.
func (s *Store) GetTicketScope(ctx context.Context, ticketID int64) (TicketScope, error) {
	var c TicketScope
	var decided sql.NullTime
	err := s.db.R.QueryRowContext(ctx, `SELECT ticket_id, round, state, failed, reason, model, input_tokens, cache_read_tokens,
		cache_write_tokens, output_tokens, created_at, decided_at FROM ticket_scope WHERE ticket_id = ?
		ORDER BY state = 'ok', round DESC LIMIT 1`, ticketID).
		Scan(&c.TicketID, &c.Round, &c.State, &c.Failed, &c.Reason, &c.Model, &c.Input, &c.CacheRead, &c.CacheWrite, &c.Output, &c.CreatedAt, &decided)
	c.DecidedAt = nullTime(decided)
	return c, mapErr(err)
}

// ApproveTicketScope approves a ticket's scope change; only one caller wins
// (ErrConflict otherwise). A declined ticket that was reopened can still be
// approved.
func (s *Store) ApproveTicketScope(ctx context.Context, ticketID int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		return s.decideScope(ctx, tx, ticketID, ScopeApproved, ScopePending, ScopeDeclined)
	})
}

// DeclineTicketScope declines a ticket's scope change and closes the ticket
// with the comment, in one transaction (ErrConflict when it was decided).
func (s *Store) DeclineTicketScope(ctx context.Context, c TicketComment) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := s.decideScope(ctx, tx, c.TicketID, ScopeDeclined, ScopePending); err != nil {
			return err
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_comments (ticket_id, user_id, author, body, created_at)
			VALUES (?, ?, ?, ?, ?)`, c.TicketID, nullID(c.UserID), c.Author, c.Body, now); err != nil {
			return mapErr(err)
		}
		_, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'closed', resolved_at = NULL, updated_at = ? WHERE id = ?`, now, c.TicketID)
		return err
	})
}

func (s *Store) decideScope(ctx context.Context, tx *sql.Tx, ticketID int64, state string, from ...string) error {
	now := s.now()
	args := []any{state, now, ticketID, ticketID}
	for _, f := range from {
		args = append(args, f)
	}
	res, err := tx.ExecContext(ctx, `UPDATE ticket_scope SET state = ?, decided_at = ? WHERE ticket_id = ?
		AND round = (SELECT MAX(round) FROM ticket_scope WHERE ticket_id = ?) AND state IN (?`+repeatMarks(len(from)-1)+`)`, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return fmt.Errorf("%w: ticket %d has no scope change to decide", ErrConflict, ticketID)
	}
	_, err = tx.ExecContext(ctx, `UPDATE tickets SET updated_at = ? WHERE id = ?`, now, ticketID)
	return err
}

// SetProjectScopeCheck turns the scope check of tickets on or off.
func (s *Store) SetProjectScopeCheck(ctx context.Context, id int64, on bool) error {
	return s.setProjectColumns(ctx, id, `scope_check = ?`, boolInt(on))
}

// Scope change statuses.
const (
	ChangeDrafting = "drafting"
	ChangePending  = "pending"
	ChangeAccepted = "accepted"
	ChangeRejected = "rejected"
	ChangeRemoved  = "removed" // accepted earlier, taken out of the context since
)

// ContextEdit replaces Old, which occurs once in the project context.
type ContextEdit struct {
	Old string `json:"old"`
	New string `json:"new"`
}

// ScopeChange is a change to a project's scope.
type ScopeChange struct {
	ID          int64
	ProjectID   int64
	TicketID    int64 // 0 when the ticket was deleted
	TicketTitle string
	Status      string
	Note        string
	Edits       []ContextEdit
	Error       string // why drafting failed; the administrator writes the note
	CreatedAt   time.Time
	DecidedAt   *time.Time
	ModelUsage
}

// Open reports whether the change still waits for a decision.
func (c ScopeChange) Open() bool { return c.Status == ChangeDrafting || c.Status == ChangePending }

const scopeChangeCols = `c.id, c.project_id, COALESCE(c.ticket_id, 0), COALESCE(t.title, ''), c.status, c.note, c.edits, c.error,
	c.model, c.input_tokens, c.cache_read_tokens, c.cache_write_tokens, c.output_tokens, c.created_at, c.decided_at
	FROM scope_changes c LEFT JOIN tickets t ON t.id = c.ticket_id`

func scanScopeChange(sc interface{ Scan(...any) error }) (ScopeChange, error) {
	var c ScopeChange
	var edits string
	var decided sql.NullTime
	if err := sc.Scan(&c.ID, &c.ProjectID, &c.TicketID, &c.TicketTitle, &c.Status, &c.Note, &edits, &c.Error,
		&c.Model, &c.Input, &c.CacheRead, &c.CacheWrite, &c.Output, &c.CreatedAt, &decided); err != nil {
		return c, mapErr(err)
	}
	c.DecidedAt = nullTime(decided)
	if err := json.Unmarshal([]byte(edits), &c.Edits); err != nil {
		return c, fmt.Errorf("scope change %d: %w", c.ID, err)
	}
	return c, nil
}

// CreateScopeChange starts a scope change for a ticket, in status drafting.
func (s *Store) CreateScopeChange(ctx context.Context, projectID, ticketID int64) (int64, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO scope_changes (project_id, ticket_id, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		projectID, nullID(ticketID), now, now)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// RedraftScopeChange moves a pending change back to drafting (ErrConflict
// when it is not pending).
func (s *Store) RedraftScopeChange(ctx context.Context, projectID, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE scope_changes SET status = ?, updated_at = ? WHERE id = ? AND project_id = ? AND status = ?`,
		ChangeDrafting, s.now(), id, projectID, ChangePending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// SaveScopeDraft stores a finished draft (or, with Error set, why there is
// none) and moves the change from drafting to pending. Usage adds up over
// repeated drafts.
func (s *Store) SaveScopeDraft(ctx context.Context, c ScopeChange) error {
	if c.Edits == nil {
		c.Edits = []ContextEdit{}
	}
	edits, err := json.Marshal(c.Edits)
	if err != nil {
		return err
	}
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `UPDATE scope_changes SET status = ?, note = ?, edits = ?, error = ?,
		model = CASE WHEN ? = '' THEN model ELSE ? END, input_tokens = input_tokens + ?, cache_read_tokens = cache_read_tokens + ?,
		cache_write_tokens = cache_write_tokens + ?, output_tokens = output_tokens + ?, updated_at = ?, drafted_at = ? WHERE id = ? AND status = ?`,
		ChangePending, c.Note, string(edits), c.Error, c.Model, c.Model, c.Input, c.CacheRead, c.CacheWrite, c.Output, now, now, c.ID, ChangeDrafting)
	if err != nil {
		return err
	}
	return affected(res)
}

// FailScopeDrafts ends drafts left running by a restart.
func (s *Store) FailScopeDrafts(ctx context.Context, reason string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE scope_changes SET status = ?, error = ?, updated_at = ? WHERE status = ?`,
		ChangePending, reason, s.now(), ChangeDrafting)
	return err
}

// GetScopeChange returns one scope change of a project.
func (s *Store) GetScopeChange(ctx context.Context, projectID, id int64) (ScopeChange, error) {
	return scanScopeChange(s.db.R.QueryRowContext(ctx, `SELECT `+scopeChangeCols+` WHERE c.project_id = ? AND c.id = ?`, projectID, id))
}

// TicketScopeChange returns a ticket's latest scope change, or ErrNotFound.
func (s *Store) TicketScopeChange(ctx context.Context, ticketID int64) (ScopeChange, error) {
	return scanScopeChange(s.db.R.QueryRowContext(ctx, `SELECT `+scopeChangeCols+` WHERE c.ticket_id = ? ORDER BY c.id DESC LIMIT 1`, ticketID))
}

// ListScopeChanges returns a project's open and accepted scope changes,
// oldest first.
func (s *Store) ListScopeChanges(ctx context.Context, projectID int64) ([]ScopeChange, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+scopeChangeCols+` WHERE c.project_id = ? AND c.status IN (?, ?, ?) ORDER BY c.id`,
		projectID, ChangeDrafting, ChangePending, ChangeAccepted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScopeChange
	for rows.Next() {
		c, err := scanScopeChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ErrContextChanged means the project context is no longer the one an edit
// was based on.
var ErrContextChanged = errors.New("the project context changed meanwhile")

// AcceptScopeChange accepts a pending change: it saves the administrator's
// note and makes newContext, plus the section of every accepted note, the
// project context. oldContext is the context the administrator saw
// (ErrContextChanged when it changed since). The result must not be longer
// than maxContext characters.
func (s *Store) AcceptScopeChange(ctx context.Context, projectID, id int64, note, oldContext, newContext string, maxContext int) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT context FROM projects WHERE id = ?`, projectID).Scan(&cur); err != nil {
			return mapErr(err)
		}
		if cur != oldContext {
			return ErrContextChanged
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE scope_changes SET status = ?, note = ?, updated_at = ?, decided_at = ? WHERE id = ? AND project_id = ? AND status = ?`,
			ChangeAccepted, note, now, now, id, projectID, ChangePending)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrConflict
		}
		return s.writeScopedContext(ctx, tx, projectID, newContext, maxContext, now)
	})
}

// RejectScopeChange drops an open change; the context is not touched.
func (s *Store) RejectScopeChange(ctx context.Context, projectID, id int64) error {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `UPDATE scope_changes SET status = ?, updated_at = ?, decided_at = ? WHERE id = ? AND project_id = ? AND status = ?`,
		ChangeRejected, now, now, id, projectID, ChangePending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return nil
}

// RemoveScopeChange takes an accepted change's note out of the context's
// section of approved scope changes; edits made elsewhere in the text stay.
func (s *Store) RemoveScopeChange(ctx context.Context, projectID, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE scope_changes SET status = ?, updated_at = ? WHERE id = ? AND project_id = ? AND status = ?`,
			ChangeRemoved, now, id, projectID, ChangeAccepted)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrConflict
		}
		var cur string
		if err := tx.QueryRowContext(ctx, `SELECT context FROM projects WHERE id = ?`, projectID).Scan(&cur); err != nil {
			return mapErr(err)
		}
		return s.writeScopedContext(ctx, tx, projectID, cur, 0, now)
	})
}

// ErrContextTooLong means a context would pass the limit.
var ErrContextTooLong = errors.New("the project context would be too long")

func (s *Store) writeScopedContext(ctx context.Context, tx *sql.Tx, projectID int64, text string, maxContext int, now time.Time) error {
	notes, err := acceptedNotes(ctx, tx, projectID)
	if err != nil {
		return err
	}
	text = WithScopeNotes(text, notes)
	if maxContext > 0 && len([]rune(text)) > maxContext {
		return ErrContextTooLong
	}
	_, err = tx.ExecContext(ctx, `UPDATE projects SET context = ?, updated_at = ? WHERE id = ?`, text, now, projectID)
	return err
}

func acceptedNotes(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID int64) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT note FROM scope_changes WHERE project_id = ? AND status = ? ORDER BY id`, projectID, ChangeAccepted)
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

// AcceptedScopeNotes returns the notes of a project's accepted scope
// changes, oldest first.
func (s *Store) AcceptedScopeNotes(ctx context.Context, projectID int64) ([]string, error) {
	return acceptedNotes(ctx, s.db.R, projectID)
}

// ScopeHeading starts the context's section of approved scope changes,
// which Copperforge writes.
const ScopeHeading = "## Approved scope changes"

const scopeIntro = "An administrator approved these changes to the project's scope. Where they differ from anything above, they apply."

// WithoutScopeNotes returns a project context without its section of
// approved scope changes: the heading up to the next heading of the same
// or a higher level.
func WithoutScopeNotes(text string) string {
	var out []string
	skip := false
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimRight(line, " \r") == ScopeHeading {
			skip = true
			continue
		}
		if skip && (strings.HasPrefix(line, "# ") || strings.HasPrefix(line, "## ")) {
			skip = false
		}
		if !skip {
			out = append(out, line)
		}
	}
	return strings.TrimRight(strings.Join(out, "\n"), " \r\n")
}

// WithScopeNotes returns a project context whose section of approved scope
// changes lists exactly notes, at the end.
func WithScopeNotes(text string, notes []string) string {
	if len(notes) == 0 {
		if !strings.Contains(text, ScopeHeading) {
			return text
		}
		return WithoutScopeNotes(text)
	}
	var b strings.Builder
	if rest := WithoutScopeNotes(text); rest != "" {
		b.WriteString(rest + "\n\n")
	}
	b.WriteString(ScopeHeading + "\n\n" + scopeIntro + "\n")
	for _, n := range notes {
		b.WriteString("\n- " + strings.Join(strings.Fields(n), " "))
	}
	return b.String()
}
