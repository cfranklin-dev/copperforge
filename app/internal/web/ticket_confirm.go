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
// wrong (required) and, when the ticket's type has a ticket trigger, starts
// its workflow again with that comment (issue #190, ticketFollowUp). Tickets
// left unanswered close by themselves after ticketConfirmDays.
// Administrators can still close a ticket directly.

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
		s.setFlash(w, r, "ok", "Thanks. The ticket is open again"+s.ticketFollowUp(context.WithoutCancel(r.Context()), t, body))
	}
	s.redirect(w, r, "/portal/tickets/"+itoa64(t.ID))
}

// ticketFollowupMax is how many times a ticket's workflow starts again by
// itself after its submitter says it still needs work (issue #190); then an
// administrator starts it with Run the workflow again.
const ticketFollowupMax = 3

// ticketFollowUp starts a reopened ticket's workflow again with the
// submitter's notes (issue #190), when its type has a ticket trigger; t is
// the ticket as it was while resolved. The notes and the resolution note
// they answer are kept on the ticket for its runs. Like a new ticket, a
// follow-up first passes the scope check and the interpreter where the
// project has them on. Past ticketFollowupMax automatic follow-ups nothing
// starts and the project log says so. It returns the end of the sentence
// the submitter sees, which says nothing about runs.
func (s *Server) ticketFollowUp(ctx context.Context, t store.Ticket, notes string) string {
	const reopened = " and the team has your comment."
	trig, err := s.store.TicketTriggerFor(ctx, t.ProjectID, t.Type)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Error("ticket follow-up: load trigger", "ticket", t.ID, "err", err)
		}
		return reopened
	}
	started, err := s.store.TakeTicketFollowup(ctx, t.ID, notes, s.resolutionNote(ctx, t), ticketFollowupMax)
	if err != nil {
		if !errors.Is(err, store.ErrConflict) {
			s.log.Error("ticket follow-up: save", "ticket", t.ID, "err", err)
		}
		return reopened
	}
	if !started {
		_ = s.store.AddProjectEvent(ctx, t.ProjectID, "warn", "ticket.followup_limit",
			fmt.Sprintf("Ticket #%d still needs work after %d automatic follow-ups; nothing started. Use Run the workflow again on the ticket page.",
				t.ID, ticketFollowupMax))
		return reopened
	}
	if t, err = s.store.GetTicket(ctx, t.ID); err != nil {
		s.log.Error("ticket follow-up: reload ticket", "err", err)
		return reopened
	}
	_ = s.store.AddProjectEvent(ctx, t.ProjectID, "info", "ticket.followup",
		fmt.Sprintf("Ticket #%d: follow-up %d of %d for %q with the submitter's notes", t.ID, t.Followups, ticketFollowupMax, trig.WorkflowName))
	// A new check never replaces an administrator's open or negative
	// decision; startTicketRun refuses those.
	if t.Scope != store.ScopePending && t.Scope != store.ScopeDeclined {
		if s.checkTicketScope(ctx, t) {
			return ". The team decides about your comment before work starts again."
		}
		if s.askTicketQuestions(ctx, t) {
			return ". Please answer the questions below so work can start again."
		}
	}
	if run, _ := s.startTicketRun(ctx, t, trig); run == 0 {
		return reopened
	}
	return " and work on it starts again with your comment."
}

// resolutionNote is the close-ticket note a resolved ticket was resolved
// with, or "" when an administrator resolved it by hand.
func (s *Server) resolutionNote(ctx context.Context, t store.Ticket) string {
	cs, err := s.store.ListTicketComments(ctx, t.ID)
	if err != nil || t.ResolvedAt == nil {
		return ""
	}
	for i := len(cs) - 1; i >= 0; i-- {
		// Both are written in one transaction with the same time.
		if cs[i].UserID == 0 && cs[i].Author == closeTicketAuthor && !cs[i].CreatedAt.Before(*t.ResolvedAt) {
			return cs[i].Body
		}
	}
	return ""
}

// handleTicketRerun lets an administrator start an open ticket's workflow
// again (issue #190), for example after the automatic follow-ups ran out.
// The run gets the ticket, every answer and the latest follow-up notes.
func (s *Server) handleTicketRerun(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	back := "/tickets/" + itoa64(t.ID)
	if why := s.ticketRerunBlocked(r.Context(), t); why != "" {
		s.setFlash(w, r, "error", why)
		s.redirect(w, r, back)
		return
	}
	run, problem := s.startTicketRunNow(context.WithoutCancel(r.Context()), t.ID)
	if run == 0 {
		s.setFlash(w, r, "error", "The workflow did not start: "+problem+".")
		s.redirect(w, r, back)
		return
	}
	s.setFlash(w, r, "ok", fmt.Sprintf("Run #%d started for the ticket.", run))
	s.redirect(w, r, back)
}

// ticketRerunBlocked says why an administrator cannot start a ticket's
// workflow again now, or "" when they can: the ticket must be open or in
// progress, not waiting for answers or a scope decision, have a ticket
// trigger and no run working on it.
func (s *Server) ticketRerunBlocked(ctx context.Context, t store.Ticket) string {
	switch {
	case !ticketActive(t):
		return "Only an open ticket can be worked on again."
	case t.NeedsInfo:
		return "The ticket waits for the submitter's answers."
	case t.Scope == store.ScopePending || t.Scope == store.ScopeDeclined:
		return "The ticket waits for a scope decision."
	}
	if _, err := s.store.TicketTriggerFor(ctx, t.ProjectID, t.Type); err != nil {
		return "Its " + t.Type + " type has no ticket trigger."
	}
	if _, err := s.store.ActiveTicketWork(ctx, t.ID); !errors.Is(err, store.ErrNotFound) {
		return "A run is already working on the ticket."
	}
	return ""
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
