package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"copperforge/internal/store"
)

// The ticket portal (issue #30) is the only part of Copperforge a portal user
// can reach (see userPath). Every handler re-checks project membership on
// each request, so removing a member takes effect immediately, and tickets
// of other users or projects answer 404. Administrators submit tickets here
// too (issue #195), for every project; they also see only their own tickets
// here and manage everyone's under /tickets.

// portalProjects lists the projects the session may submit tickets for:
// every project for an administrator, a portal user's memberships otherwise.
func (s *Server) portalProjects(ctx context.Context, sess *session) ([]store.Project, error) {
	if !sess.isUser() {
		return s.store.ListProjects(ctx)
	}
	return s.store.MemberProjects(ctx, sess.UserID)
}

// portalAllowed reports whether the session may use the portal for a project.
func (s *Server) portalAllowed(ctx context.Context, sess *session, projectID int64) (bool, error) {
	if sess.isUser() {
		return s.store.IsMember(ctx, sess.UserID, projectID)
	}
	_, err := s.store.GetProject(ctx, projectID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ownTickets narrows a filter to the session's own tickets, whatever the
// request's query says.
func ownTickets(sess *session, f store.TicketFilter) store.TicketFilter {
	f.UserID, f.ByAdmin, f.MemberOnly = sess.UserID, sess.UserID == 0, sess.isUser()
	return f
}

type portalHome struct {
	Projects []store.Project
	Tickets  []store.Ticket
	Changes  map[int64]ticketChange // by ticket ID (issue #120)
	Filters  ticketFilters          // issue #177
	// Confirm counts the user's resolved tickets, which wait for their
	// answer (issue #161), when the list does not show them.
	Confirm int
	Empty   string
}

// portalTicketQuery parses the portal's filters: project, type and status.
// Without a status it shows the active tickets (open or in progress); the
// form's "Any status" sends an empty one.
func portalTicketQuery(r *http.Request) ticketQuery {
	q := parseTicketQuery(r)
	q.Priority, q.Age = "", ""
	if !r.URL.Query().Has("status") {
		q.Status = "active"
	}
	return q
}

func (s *Server) handlePortal(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	projects, err := s.portalProjects(r.Context(), sess)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	q := portalTicketQuery(r)
	tickets, err := s.store.ListTickets(r.Context(), ownTickets(sess, q.filter(time.Now())))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := portalHome{Projects: projects, Tickets: tickets, Changes: s.ticketChanges(r.Context(), tickets),
		Filters: ticketFilters{Query: q, Action: "/portal", Statuses: store.TicketStatuses, Types: store.TicketTypes, Projects: projects,
			Filtered: q != ticketQuery{Status: "active"}},
		Empty: "No tickets match."}
	if !d.Filters.Filtered {
		d.Empty = "You have no open tickets."
	}
	if q.Status != "" && q.Status != "resolved" {
		resolved, err := s.store.ListTickets(r.Context(), ownTickets(sess, store.TicketFilter{Status: "resolved"}))
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Confirm = len(resolved)
	}
	s.page(w, r, http.StatusOK, "portal", "portal", "My tickets", d)
}

type portalTicketForm struct {
	Projects   []store.Project
	Types      []string
	Priorities []string
	MaxImages  int    // issue #99
	MaxImageMB string // per image
}

func (s *Server) portalForm(r *http.Request, sess *session, v url.Values) (formData, error) {
	projects, err := s.portalProjects(r.Context(), sess)
	return formData{Values: v, Errors: formErrors{}, Extra: portalTicketForm{
		Projects: projects, Types: store.TicketTypes, Priorities: store.TicketPriorities,
		MaxImages: store.MaxTicketImages, MaxImageMB: fmt.Sprintf("%.2g", float64(store.MaxTicketImageBytes)/1e6),
	}}, err
}

func (s *Server) handlePortalTicketNew(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	f, err := s.portalForm(r, sess, url.Values{
		"project_id": {r.URL.Query().Get("project_id")}, "type": {""}, "priority": {"normal"}, // no type until the submitter picks one (issue #75)
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "portal_ticket_form", "portal", "New ticket", f)
}

func (s *Server) handlePortalTicketCreate(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	// The form is multipart when it carries images (issue #99); the CSRF
	// check has usually parsed it already.
	if err := r.ParseMultipartForm(maxTicketUpload); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		s.errorPage(w, r, http.StatusRequestEntityTooLarge, "The ticket could not be read; the images may be too large.")
		return
	}
	f := newForm(r)
	images, imgErr := readTicketImages(r)
	if imgErr != "" {
		f.Errors[ticketImagesField] = imgErr + " Choose the images again."
	}
	t := store.Ticket{
		UserID:   sess.UserID,
		ByAdmin:  sess.UserID == 0,
		Title:    f.text("title", "Title", true, 200),
		Body:     f.text("body", "Description", false, 20000),
		Type:     f.Values.Get("type"),
		Priority: f.Values.Get("priority"),
	}
	if !store.ValidTicketType(t.Type) {
		f.Errors["type"] = "Choose a type."
	}
	if !store.ValidTicketPriority(t.Priority) {
		f.Errors["priority"] = "Choose a priority."
	}
	pid, err := strconv.ParseInt(f.Values.Get("project_id"), 10, 64)
	member := false
	if err == nil && pid > 0 {
		if member, err = s.portalAllowed(r.Context(), sess, pid); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if !member {
		f.Errors["project_id"] = "Choose one of your projects."
	}
	t.ProjectID = pid
	if f.Errors.any() {
		pf, err := s.portalForm(r, sess, f.Values)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		pf.Errors = f.Errors
		s.page(w, r, http.StatusUnprocessableEntity, "portal_ticket_form", "portal", "New ticket", pf)
		return
	}
	id, err := s.store.CreateTicket(r.Context(), t)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.store.AddTicketImages(r.Context(), id, images); err != nil {
		_ = s.store.DeleteTicket(r.Context(), id)
		s.serverError(w, r, err)
		return
	}
	p, _ := s.store.GetProject(r.Context(), pid)
	note := ""
	if len(images) > 0 {
		note = fmt.Sprintf(" with %d image(s)", len(images))
	}
	_ = s.store.AddProjectEvent(r.Context(), pid, "info", "ticket.created",
		"Ticket #"+itoa64(id)+" ("+t.Type+", "+t.Priority+") submitted for \""+p.Name+"\" by "+sess.name()+note)
	_ = s.mirrorTicket(r.Context(), id, false) // failures are recorded on the ticket for the administrator
	// Failures go to the project log, never to the submitter.
	switch s.triggerTicketWorkflow(r.Context(), id, false) {
	case waitScope:
		s.setFlash(w, r, "ok", "Ticket submitted. The team decides about it before work starts.")
	case waitAnswers:
		s.setFlash(w, r, "ok", "Ticket submitted. Please answer the questions below so work can start.")
	default:
		s.setFlash(w, r, "ok", "Ticket submitted.")
	}
	s.redirect(w, r, "/portal/tickets/"+itoa64(id))
}

// portalTicket loads a ticket the session's person submitted, in a project
// they may still use the portal for; anything else is a 404.
func (s *Server) portalTicket(w http.ResponseWriter, r *http.Request, sess *session) (store.Ticket, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return store.Ticket{}, false
	}
	t, err := s.store.GetTicket(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return t, false
	}
	if !sess.submitted(t) {
		s.notFound(w, r)
		return t, false
	}
	member, err := s.portalAllowed(r.Context(), sess, t.ProjectID)
	if err != nil {
		s.serverError(w, r, err)
		return t, false
	}
	if !member {
		s.notFound(w, r)
		return t, false
	}
	return t, true
}

func (s *Server) handlePortalTicket(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	t, ok := s.portalTicket(w, r, sess)
	if !ok {
		return
	}
	d, err := s.ticketDetail(r, t, formData{}, false)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "portal_ticket", "portal", "Ticket #"+itoa64(t.ID), d)
}

func (s *Server) handlePortalTicketComment(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	t, ok := s.portalTicket(w, r, sess)
	if !ok {
		return
	}
	f, body := commentForm(r)
	if f.Errors.any() {
		d, err := s.ticketDetail(r, t, f, false)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.page(w, r, http.StatusUnprocessableEntity, "portal_ticket", "portal", "Ticket #"+itoa64(t.ID), d)
		return
	}
	if _, err := s.store.AddTicketComment(r.Context(), store.TicketComment{
		TicketID: t.ID, UserID: sess.UserID, Author: sess.name(), Body: body,
	}); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.mirrorComment(r.Context(), t.ID, sess.name(), body)
	s.setFlash(w, r, "ok", "Comment added.")
	s.redirect(w, r, "/portal/tickets/"+itoa64(t.ID))
}
