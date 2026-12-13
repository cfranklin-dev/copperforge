package store

import (
	"context"
	"database/sql"
	"slices"
	"time"
)

// Ticket types, priorities and statuses (issue #30).
var (
	TicketTypes      = []string{"bug", "feature", "question", "task"}
	TicketPriorities = []string{"low", "normal", "high", "urgent"}
	TicketStatuses   = []string{"open", "in_progress", "resolved", "closed"}
)

// ValidTicketType reports whether t is a known ticket type.
func ValidTicketType(t string) bool { return slices.Contains(TicketTypes, t) }

// ValidTicketPriority reports whether p is a known ticket priority.
func ValidTicketPriority(p string) bool { return slices.Contains(TicketPriorities, p) }

// ValidTicketStatus reports whether st is a known ticket status.
func ValidTicketStatus(st string) bool { return slices.Contains(TicketStatuses, st) }

// Ticket is a request submitted for a project, usually through the portal.
// Ticket text is untrusted user input. It reaches a model only through a
// ticket trigger the administrator set up (issue #34), wrapped in an
// untrusted-data notice, or as a mirrored Forgejo issue (issue #27).
type Ticket struct {
	ID          int64
	ProjectID   int64
	ProjectName string
	UserID      int64  // submitter; 0 = the built-in administrator (ByAdmin) or a deleted user
	ByAdmin     bool   // the built-in administrator submitted it (issue #195)
	Submitter   string // submitter's display name ("" for a deleted user)
	Title       string
	Body        string
	Type        string
	Priority    string
	Status      string
	CreatedAt   time.Time
	UpdatedAt   time.Time

	Comments int // number of comments
	Images   int // number of attached images (issue #99)
	// ResolvedAt is when the ticket became resolved (issue #161); nil
	// unless its status is resolved.
	ResolvedAt *time.Time
	// NeedsInfo: the interpreter asked the submitter questions that are
	// not answered yet, so the ticket trigger has not started (issue #106).
	NeedsInfo bool
	// Scope is the state of the ticket's scope check (issue #176; "" = not
	// checked). While it is pending or declined, no workflow starts.
	// ScopeApproved: an administrator approved a scope change for it, for
	// the ticket itself or an earlier follow-up.
	Scope         string
	ScopeApproved bool
	// Follow-ups (issue #190): when the submitter says a resolved ticket
	// still needs work, its workflow starts again. Followups counts those
	// automatic runs; FollowupNotes is the submitter's latest "still needs
	// work" comment (untrusted) and FollowupResolution the resolution note
	// it answered. Both go into later runs of the ticket.
	Followups          int
	FollowupNotes      string
	FollowupResolution string

	// Mirror on the global Forgejo instance (issue #27).
	ForgeRepo  string // owner/repo
	ForgeIssue int    // 0 = not mirrored
	ForgeURL   string
	ForgeError string // last mirroring failure
}

// NeedsScope reports whether the ticket waits for an administrator's scope
// decision (issue #176).
func (t Ticket) NeedsScope() bool { return t.Scope == ScopePending }

// TicketComment is a reply on a ticket from the submitter or the administrator.
type TicketComment struct {
	ID        int64
	TicketID  int64
	UserID    int64 // 0 = administrator
	Author    string
	Body      string
	CreatedAt time.Time
}

const ticketCols = `t.id, t.project_id, p.name, COALESCE(t.user_id, 0), t.by_admin,
	COALESCE(NULLIF(u.display_name, ''), u.username, CASE WHEN t.by_admin THEN '` + BuiltinAdminName + `' ELSE '' END), t.title, t.body, t.type, t.priority, t.status,
	t.created_at, t.updated_at, (SELECT COUNT(*) FROM ticket_comments c WHERE c.ticket_id = t.id),
	(SELECT COUNT(*) FROM ticket_images i WHERE i.ticket_id = t.id),
	EXISTS (SELECT 1 FROM ticket_questions q WHERE q.ticket_id = t.id AND q.state = 'pending'),
	COALESCE((SELECT sc.state FROM ticket_scope sc WHERE sc.ticket_id = t.id ORDER BY sc.round DESC LIMIT 1), ''),
	EXISTS (SELECT 1 FROM ticket_scope sc WHERE sc.ticket_id = t.id AND sc.state = 'approved'),
	t.forge_repo, t.forge_issue, t.forge_url, t.forge_error, t.resolved_at,
	t.followups, t.followup_notes, t.followup_resolution`

const ticketFrom = ` FROM tickets t JOIN projects p ON p.id = t.project_id LEFT JOIN users u ON u.id = t.user_id`

func scanTicket(sc interface{ Scan(...any) error }) (Ticket, error) {
	var t Ticket
	var resolved sql.NullTime
	err := sc.Scan(&t.ID, &t.ProjectID, &t.ProjectName, &t.UserID, &t.ByAdmin, &t.Submitter, &t.Title, &t.Body, &t.Type,
		&t.Priority, &t.Status, &t.CreatedAt, &t.UpdatedAt, &t.Comments, &t.Images, &t.NeedsInfo, &t.Scope, &t.ScopeApproved,
		&t.ForgeRepo, &t.ForgeIssue, &t.ForgeURL, &t.ForgeError, &resolved,
		&t.Followups, &t.FollowupNotes, &t.FollowupResolution)
	t.ResolvedAt = nullTime(resolved)
	return t, err
}

// CreateTicket inserts a ticket and returns its ID.
func (s *Store) CreateTicket(ctx context.Context, t Ticket) (int64, error) {
	if t.Status == "" {
		t.Status = "open"
	}
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO tickets
		(project_id, user_id, by_admin, title, body, type, priority, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.ProjectID, nullID(t.UserID), t.ByAdmin && t.UserID == 0, t.Title, t.Body, t.Type, t.Priority, t.Status, now, now)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// GetTicket returns one ticket.
func (s *Store) GetTicket(ctx context.Context, id int64) (Ticket, error) {
	t, err := scanTicket(s.db.R.QueryRowContext(ctx, `SELECT `+ticketCols+ticketFrom+` WHERE t.id = ?`, id))
	return t, mapErr(err)
}

// TicketFilter narrows ListTickets. Zero values match everything.
type TicketFilter struct {
	ProjectID     int64
	UserID        int64 // only this submitter's tickets
	ByAdmin       bool  // only the built-in administrator's own tickets (issue #195)
	MemberOnly    bool  // with UserID: only projects the user is still a member of
	Status        string
	Active        bool // only open or in-progress tickets
	Priority      string
	Type          string
	CreatedAfter  time.Time // newer than
	CreatedBefore time.Time // older than
	Limit         int
}

// ListTickets returns matching tickets, newest first.
func (s *Store) ListTickets(ctx context.Context, f TicketFilter) ([]Ticket, error) {
	q := `SELECT ` + ticketCols + ticketFrom + ` WHERE 1 = 1`
	var args []any
	if f.ProjectID > 0 {
		q += ` AND t.project_id = ?`
		args = append(args, f.ProjectID)
	}
	if f.UserID > 0 {
		q += ` AND t.user_id = ?`
		args = append(args, f.UserID)
		if f.MemberOnly {
			q += ` AND EXISTS (SELECT 1 FROM project_members m WHERE m.user_id = t.user_id AND m.project_id = t.project_id)`
		}
	}
	if f.ByAdmin {
		q += ` AND t.by_admin = 1`
	}
	if f.Active {
		q += ` AND t.status IN ('open', 'in_progress')`
	}
	for _, c := range []struct{ col, v string }{{"t.status", f.Status}, {"t.priority", f.Priority}, {"t.type", f.Type}} {
		if c.v != "" {
			q += ` AND ` + c.col + ` = ?`
			args = append(args, c.v)
		}
	}
	if !f.CreatedAfter.IsZero() {
		q += ` AND t.created_at > ?`
		args = append(args, f.CreatedAfter.UTC())
	}
	if !f.CreatedBefore.IsZero() {
		q += ` AND t.created_at < ?`
		args = append(args, f.CreatedBefore.UTC())
	}
	limit := f.Limit
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	q += ` ORDER BY t.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Ticket
	for rows.Next() {
		t, err := scanTicket(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// UpdateTicketTriage sets a ticket's status, priority and type.
func (s *Store) UpdateTicketTriage(ctx context.Context, id int64, status, priority, typ string) error {
	// resolved_at starts when the status becomes resolved (issue #161).
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `UPDATE tickets SET status = ?, priority = ?, type = ?, updated_at = ?,
		resolved_at = CASE WHEN ? = 'resolved' THEN (CASE WHEN status = 'resolved' THEN resolved_at ELSE ? END) ELSE NULL END
		WHERE id = ?`, status, priority, typ, now, status, now, id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// SetTicketForgeIssue records the Forgejo issue a ticket is mirrored to and
// clears any earlier mirroring error.
func (s *Store) SetTicketForgeIssue(ctx context.Context, id int64, repo string, number int, url string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE tickets SET forge_repo = ?, forge_issue = ?, forge_url = ?, forge_error = '' WHERE id = ?`,
		repo, number, url, id)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetTicketForgeError records (or, when empty, clears) the last mirroring failure.
func (s *Store) SetTicketForgeError(ctx context.Context, id int64, msg string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE tickets SET forge_error = ? WHERE id = ?`, msg, id)
	return err
}

// DeleteTicket removes a ticket and its comments.
func (s *Store) DeleteTicket(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM tickets WHERE id = ?`, id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// AddTicketComment appends a comment and touches the ticket.
func (s *Store) AddTicketComment(ctx context.Context, c TicketComment) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO ticket_comments (ticket_id, user_id, author, body, created_at)
			VALUES (?, ?, ?, ?, ?)`, c.TicketID, nullID(c.UserID), c.Author, c.Body, now)
		if err != nil {
			return mapErr(err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE tickets SET updated_at = ? WHERE id = ?`, now, c.TicketID)
		return err
	})
	return id, err
}

// ListTicketComments returns a ticket's comments, oldest first.
func (s *Store) ListTicketComments(ctx context.Context, ticketID int64) ([]TicketComment, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, ticket_id, COALESCE(user_id, 0), author, body, created_at
		FROM ticket_comments WHERE ticket_id = ? ORDER BY id`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TicketComment
	for rows.Next() {
		var c TicketComment
		if err := rows.Scan(&c.ID, &c.TicketID, &c.UserID, &c.Author, &c.Body, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ResolveTicket adds a comment and marks the ticket resolved in one
// transaction (close-ticket steps, issues #36 and #161): the submitter then
// confirms the fix (ConfirmTicket) or the ticket closes by itself a week
// later (CloseStaleResolved). A ticket whose submitter was deleted is closed
// at once, and a closed ticket only gets the comment. It returns the
// ticket's earlier status and the new one.
func (s *Store) ResolveTicket(ctx context.Context, c TicketComment) (prev, status string, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var asks bool // there is a submitter to ask
		if err := tx.QueryRowContext(ctx, `SELECT status, user_id IS NOT NULL OR by_admin FROM tickets WHERE id = ?`, c.TicketID).Scan(&prev, &asks); err != nil {
			return err
		}
		now := s.now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_comments (ticket_id, user_id, author, body, created_at)
			VALUES (?, ?, ?, ?, ?)`, c.TicketID, nullID(c.UserID), c.Author, c.Body, now); err != nil {
			return err
		}
		switch {
		case prev == "closed":
			status = prev
			return nil
		case !asks:
			status = "closed"
			_, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'closed', resolved_at = NULL, updated_at = ? WHERE id = ?`, now, c.TicketID)
			return err
		}
		status = "resolved"
		_, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'resolved', updated_at = ?,
			resolved_at = CASE WHEN status = 'resolved' THEN resolved_at ELSE ? END WHERE id = ?`, now, now, c.TicketID)
		return err
	})
	return prev, status, mapErr(err)
}

// ConfirmTicket records the submitter's answer to a resolved ticket (issue
// #161): fixed closes it, not fixed reopens it; a non-empty comment is
// added first. It returns ErrConflict when the ticket is not resolved.
func (s *Store) ConfirmTicket(ctx context.Context, c TicketComment, fixed bool) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM tickets WHERE id = ?`, c.TicketID).Scan(&status); err != nil {
			return err
		}
		if status != "resolved" {
			return ErrConflict
		}
		now := s.now()
		if c.Body != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_comments (ticket_id, user_id, author, body, created_at)
				VALUES (?, ?, ?, ?, ?)`, c.TicketID, nullID(c.UserID), c.Author, c.Body, now); err != nil {
				return err
			}
		}
		next := "open"
		if fixed {
			next = "closed"
		}
		_, err := tx.ExecContext(ctx, `UPDATE tickets SET status = ?, resolved_at = NULL, updated_at = ? WHERE id = ?`, next, now, c.TicketID)
		return err
	}))
}

// TakeTicketFollowup records a reopened ticket's follow-up (issue #190): the
// submitter's notes and the resolution note they answered, kept for the
// ticket's later runs. It then counts one more automatic follow-up run and
// reports true, unless the ticket already had max of them (then an
// administrator decides) or is no longer open. Only one caller wins the
// count for a reopening.
func (s *Store) TakeTicketFollowup(ctx context.Context, ticketID int64, notes, resolution string, max int) (bool, error) {
	var started bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var status string
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT status, followups FROM tickets WHERE id = ?`, ticketID).Scan(&status, &n); err != nil {
			return err
		}
		if status != "open" {
			return ErrConflict
		}
		// Questions still open from before the ticket was resolved are moot.
		if _, err := tx.ExecContext(ctx, `UPDATE ticket_questions SET state = 'skipped', answered_at = ? WHERE ticket_id = ? AND state = 'pending'`,
			s.now(), ticketID); err != nil {
			return err
		}
		started = n < max
		if started {
			n++
		}
		_, err := tx.ExecContext(ctx, `UPDATE tickets SET followups = ?, followup_notes = ?, followup_resolution = ?, updated_at = ? WHERE id = ?`,
			n, notes, resolution, s.now(), ticketID)
		return err
	})
	return started, mapErr(err)
}

// CloseStaleResolved closes the tickets resolved before cutoff that their
// submitters never confirmed (issue #161), each with the comment, and
// returns their IDs. Resolved tickets without a resolved time get the
// current time first.
func (s *Store) CloseStaleResolved(ctx context.Context, cutoff time.Time, author, comment string) ([]int64, error) {
	var ids []int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// A resolved ticket without a time (resolved before migration 0060)
		// starts its wait now.
		if _, err := tx.ExecContext(ctx, `UPDATE tickets SET resolved_at = ? WHERE status = 'resolved' AND resolved_at IS NULL`, s.now()); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM tickets WHERE status = 'resolved' AND resolved_at IS NOT NULL AND resolved_at < ?`, cutoff.UTC())
		if err != nil {
			return err
		}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		now := s.now()
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_comments (ticket_id, user_id, author, body, created_at)
				VALUES (?, NULL, ?, ?, ?)`, id, author, comment, now); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tickets SET status = 'closed', resolved_at = NULL, updated_at = ? WHERE id = ?`, now, id); err != nil {
				return err
			}
		}
		return nil
	})
	return ids, mapErr(err)
}
