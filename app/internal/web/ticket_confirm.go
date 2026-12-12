package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"copperforge/internal/store"
)

// Confirming a resolved ticket (issue #161): a close-ticket step marks the
// ticket resolved and the submitter answers on the portal whether it is
// fixed. Yes closes it; No reopens it with a comment saying what is still
// wrong (required). Tickets left unanswered close by themselves after
// ticketConfirmDays. Administrators can still close a ticket directly.

const ticketConfirmDays = 7

// ticketConfirmWait is how long a resolved ticket waits for an answer.
const ticketConfirmWait = ticketConfirmDays * 24 * time.Hour

// ticketAutoCloseTick is how often unanswered resolved tickets are closed.
var ticketAutoCloseTick = time.Hour

// ticketAutoCloseNote is the comment on a ticket closed for want of an answer.
var ticketAutoCloseNote = fmt.Sprintf("Closed automatically: the fix was not confirmed within %d days. Open a new ticket if the problem is back.", ticketConfirmDays)

// ticketCloseDue is when a resolved ticket closes by itself, or nil.
func ticketCloseDue(t store.Ticket) *time.Time {
	if t.Status != "resolved" || t.ResolvedAt == nil {
		return nil
	}
	due := t.ResolvedAt.Add(ticketConfirmWait)
	return &due
}

func (s *Server) handlePortalTicketConfirm(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.portalUser(w, r)
	if !ok {
		return
	}
	t, ok := s.portalTicket(w, r, sess)
	if !ok {
		return
	}
	f := newForm(r)
	fixed := f.Values.Get("fixed") == "yes"
	body := f.text("confirm_comment", "What is still wrong", !fixed, 20000)
	if t.Status != "resolved" {
		s.setFlash(w, r, "error", "This ticket is no longer waiting for your answer.")
		s.redirect(w, r, "/portal/tickets/"+itoa64(t.ID))
		return
	}
	if f.Errors.any() {
		d, err := s.ticketDetail(r, t, formData{})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.ConfirmForm = f
		s.page(w, r, http.StatusUnprocessableEntity, "portal_ticket", "portal", "Ticket #"+itoa64(t.ID), d)
		return
	}
	err := s.store.ConfirmTicket(r.Context(), store.TicketComment{TicketID: t.ID, UserID: sess.UserID, Author: sess.UserName, Body: body}, fixed)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "error", "This ticket is no longer waiting for your answer.")
		s.redirect(w, r, "/portal/tickets/"+itoa64(t.ID))
		return
	case err != nil:
		s.storeError(w, r, err)
		return
	}
	if body != "" {
		_ = s.mirrorComment(r.Context(), t.ID, sess.UserName, body)
	}
	_ = s.syncTicketState(r.Context(), t.ID)
	if fixed {
		_ = s.store.AddProjectEvent(r.Context(), t.ProjectID, "info", "ticket.confirmed",
			fmt.Sprintf("Ticket #%d in %q closed: %s confirmed the fix", t.ID, t.ProjectName, sess.UserName))
		s.setFlash(w, r, "ok", "Thanks for confirming. The ticket is closed.")
	} else {
		_ = s.store.AddProjectEvent(r.Context(), t.ProjectID, "warn", "ticket.reopened",
			fmt.Sprintf("Ticket #%d in %q reopened: %s says it is not fixed", t.ID, t.ProjectName, sess.UserName))
		s.setFlash(w, r, "ok", "Thanks. The ticket is open again and the team has your comment.")
	}
	s.redirect(w, r, "/portal/tickets/"+itoa64(t.ID))
}

// closeUnconfirmedTickets closes the resolved tickets nobody confirmed in
// time and returns how many it closed.
func (s *Server) closeUnconfirmedTickets(ctx context.Context, now time.Time) int {
	ids, err := s.store.CloseStaleResolved(ctx, now.Add(-ticketConfirmWait), closeTicketAuthor, ticketAutoCloseNote)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("close unconfirmed tickets", "err", err)
		}
		return 0
	}
	for _, id := range ids {
		_ = s.mirrorComment(ctx, id, closeTicketAuthor, ticketAutoCloseNote)
		_ = s.syncTicketState(ctx, id)
		if t, err := s.store.GetTicket(ctx, id); err == nil {
			_ = s.store.AddProjectEvent(ctx, t.ProjectID, "info", "ticket.closed",
				fmt.Sprintf("Ticket #%d in %q closed automatically: the fix was not confirmed within %d days", id, t.ProjectName, ticketConfirmDays))
		}
	}
	return len(ids)
}

// ticketAutoCloseLoop runs closeUnconfirmedTickets until ctx ends.
func (s *Server) ticketAutoCloseLoop(ctx context.Context) {
	t := time.NewTicker(ticketAutoCloseTick)
	defer t.Stop()
	for {
		s.closeUnconfirmedTickets(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// emptyForm is a fresh form with no values or errors.
func emptyForm() formData { return formData{Values: url.Values{}, Errors: formErrors{}} }
