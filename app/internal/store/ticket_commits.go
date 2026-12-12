package store

import (
	"context"
	"strings"
	"time"
)

// Kinds of ticket commits (issue #120).
const (
	TicketCommitChange = "commit" // a commit step's commit on the run branch
	TicketCommitMerge  = "merge"  // a merge step's commit on the dev branch
)

// TicketCommit links a ticket to a commit that carries its change (issue
// #120).
type TicketCommit struct {
	TicketID  int64
	ProjectID int64
	RunID     int64 // 0 once the run is deleted
	Commit    string
	Kind      string // TicketCommitChange or TicketCommitMerge
	CreatedAt time.Time
}

// Short is the commit's abbreviated ID.
func (c TicketCommit) Short() string { return c.Commit[:min(7, len(c.Commit))] }

// AddTicketCommit records that a run of a ticket made commit. Runs without
// a ticket, empty commits and repeats are ignored.
func (s *Store) AddTicketCommit(ctx context.Context, run Run, commit, kind string) error {
	if run.TicketID == 0 || commit == "" {
		return nil
	}
	_, err := s.db.W.ExecContext(ctx, `INSERT OR IGNORE INTO ticket_commits (ticket_id, project_id, run_id, commit_hash, kind, created_at)
		SELECT id, ?, ?, ?, ?, ? FROM tickets WHERE id = ?`, run.ProjectID, run.ID, commit, kind, s.now(), run.TicketID)
	return mapErr(err)
}

// TicketCommits returns the commits of the given tickets, oldest first,
// keyed by ticket ID.
func (s *Store) TicketCommits(ctx context.Context, ticketIDs ...int64) (map[int64][]TicketCommit, error) {
	out := map[int64][]TicketCommit{}
	if len(ticketIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(ticketIDs))
	for i, id := range ticketIDs {
		args[i] = id
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT ticket_id, project_id, COALESCE(run_id, 0), commit_hash, kind, created_at
		FROM ticket_commits WHERE ticket_id IN (?`+strings.Repeat(", ?", len(ticketIDs)-1)+`) ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c TicketCommit
		if err := rows.Scan(&c.TicketID, &c.ProjectID, &c.RunID, &c.Commit, &c.Kind, &c.CreatedAt); err != nil {
			return nil, err
		}
		out[c.TicketID] = append(out[c.TicketID], c)
	}
	return out, rows.Err()
}
