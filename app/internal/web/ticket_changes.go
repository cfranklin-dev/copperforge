package web

import (
	"context"
	"errors"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Ticket change status (issue #120): the commits a ticket's runs made
// (store.TicketCommits) and whether they are in the project's dev branch
// (the default branch) or its prod branch, read from Copperforge's copy of
// the repository. The portal shows only the status and short commit IDs:
// never run IDs, branch names, workflow names or agent text.

// Change states, from least to most advanced.
const (
	changeNone    = ""        // no commits yet
	changeUnknown = "unknown" // the repository is busy or unreadable
	changePending = "pending" // committed, not merged into dev
	changeDev     = "dev"     // in the dev branch, not in prod
	changeProd    = "prod"    // in the prod branch
)

// ticketCommitView is one commit with where it is.
type ticketCommitView struct {
	store.TicketCommit
	Dev, Prod bool
}

// ticketChange is a ticket's change status.
type ticketChange struct {
	State      string
	ProdExists bool // the project has a prod branch (it is created by the first promotion)
	Commits    []ticketCommitView
}

// ticketChanges returns the change status of each ticket that has commits.
// A busy or broken repository gives changeUnknown, never an error, so the
// portal always renders.
func (s *Server) ticketChanges(ctx context.Context, tickets []store.Ticket) map[int64]ticketChange {
	out := map[int64]ticketChange{}
	ids := make([]int64, 0, len(tickets))
	for _, t := range tickets {
		ids = append(ids, t.ID)
	}
	byTicket, err := s.store.TicketCommits(ctx, ids...)
	if err != nil {
		s.log.Warn("ticket commits", "err", err)
		return out
	}
	byProject := map[int64][]string{}
	for _, cs := range byTicket {
		for _, c := range cs {
			byProject[c.ProjectID] = append(byProject[c.ProjectID], c.Commit)
		}
	}
	reach := map[int64]gitrepo.Reach{}
	failed := map[int64]bool{}
	for pid, commits := range byProject {
		rc, err := s.repos.TicketReach(ctx, pid, commits)
		if err != nil {
			if !errors.Is(err, gitrepo.ErrBusy) {
				s.log.Warn("ticket change status", "project", pid, "err", err)
			}
			failed[pid] = true
			continue
		}
		reach[pid] = rc
	}
	for tid, cs := range byTicket {
		ch := ticketChange{State: changePending}
		for _, c := range cs {
			if failed[c.ProjectID] {
				ch.State = changeUnknown
				ch.Commits = append(ch.Commits, ticketCommitView{TicketCommit: c})
				continue
			}
			rc := reach[c.ProjectID]
			v := ticketCommitView{TicketCommit: c, Dev: rc.Dev[c.Commit], Prod: rc.Prod[c.Commit]}
			ch.ProdExists = ch.ProdExists || rc.ProdExists
			ch.Commits = append(ch.Commits, v)
			switch {
			case ch.State == changeUnknown:
			case v.Prod:
				ch.State = changeProd
			case v.Dev && ch.State != changeProd:
				ch.State = changeDev
			}
		}
		out[tid] = ch
	}
	return out
}

// ticketChangeOf returns one ticket's change status.
func (s *Server) ticketChangeOf(ctx context.Context, t store.Ticket) ticketChange {
	return s.ticketChanges(ctx, []store.Ticket{t})[t.ID]
}
