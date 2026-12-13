package web

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"copperforge/internal/store"
)

// Ticket list filters (issue #30, project tab in #31). Unknown values are
// ignored rather than rejected so a stale link still renders.

type option struct{ Value, Label string }

var ticketAges = []option{
	{"", "Any age"}, {"day", "Last 24 hours"}, {"week", "Last 7 days"}, {"month", "Last 30 days"}, {"older", "Older than 30 days"},
}

// ticketQuery is the parsed filter form of a ticket list.
type ticketQuery struct {
	Status, Priority, Type, Age string
	ProjectID                   int64
}

func (q ticketQuery) Active() bool {
	return q.Status != "" || q.Priority != "" || q.Type != "" || q.Age != "" || q.ProjectID != 0
}

func parseTicketQuery(r *http.Request) ticketQuery {
	v := r.URL.Query()
	q := ticketQuery{}
	if st := v.Get("status"); store.ValidTicketStatus(st) || st == "active" {
		q.Status = st
	}
	if p := v.Get("priority"); store.ValidTicketPriority(p) {
		q.Priority = p
	}
	if t := v.Get("type"); store.ValidTicketType(t) {
		q.Type = t
	}
	for _, a := range ticketAges {
		if a.Value == v.Get("age") {
			q.Age = a.Value
		}
	}
	if pid, err := strconv.ParseInt(v.Get("project_id"), 10, 64); err == nil && pid > 0 {
		q.ProjectID = pid
	}
	return q
}

// filter converts the query into a store filter. "active" means open or in progress.
func (q ticketQuery) filter(now time.Time) store.TicketFilter {
	f := store.TicketFilter{ProjectID: q.ProjectID, Status: q.Status, Priority: q.Priority, Type: q.Type}
	if q.Status == "active" {
		f.Status, f.Active = "", true
	}
	day := 24 * time.Hour
	switch q.Age {
	case "day":
		f.CreatedAfter = now.Add(-day)
	case "week":
		f.CreatedAfter = now.Add(-7 * day)
	case "month":
		f.CreatedAfter = now.Add(-30 * day)
	case "older":
		f.CreatedBefore = now.Add(-30 * day)
	}
	return f
}

// listTickets runs a ticket query.
func (s *Server) listTickets(r *http.Request, q ticketQuery) ([]store.Ticket, error) {
	return s.store.ListTickets(r.Context(), q.filter(time.Now()))
}

// ticketFilters is what the filter bar template needs; an empty list hides
// its filter.
type ticketFilters struct {
	Query      ticketQuery
	Action     string // form action
	Statuses   []string
	Priorities []string
	Types      []string
	Ages       []option
	Projects   []store.Project
	Filtered   bool // the list differs from the page's default: offer Clear
}

func newTicketFilters(q ticketQuery, action string, projects []store.Project) ticketFilters {
	return ticketFilters{Query: q, Action: action, Statuses: store.TicketStatuses, Priorities: store.TicketPriorities,
		Types: store.TicketTypes, Ages: ticketAges, Projects: projects, Filtered: q.Active()}
}

type ticketsData struct {
	Filters ticketFilters
	Tickets []store.Ticket
}

func (s *Server) handleTickets(w http.ResponseWriter, r *http.Request) {
	q := parseTicketQuery(r)
	tickets, err := s.listTickets(r, q)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "tickets", "tickets", "Tickets",
		ticketsData{Filters: newTicketFilters(q, "/tickets", projects), Tickets: tickets})
}

type ticketDetail struct {
	Ticket     store.Ticket
	Comments   []store.TicketComment
	Statuses   []string
	Priorities []string
	Types      []string
	Form       formData // comment form
	CanMirror  bool     // the ticket can be mirrored to Forgejo now (issue #27)
	Images     []store.TicketImage
	// Interpreter questions (issue #106); nil when the ticket has none.
	Questions *store.TicketQuestions
	// EarlierQuestions are the asked rounds before it (issue #190).
	EarlierQuestions []store.TicketQuestions
	AnswerForm       formData // the portal answers form
	CanAnswer        bool     // the questions are pending and the ticket is active
	// Change is where the ticket's commits are (issue #120).
	Change ticketChange
	// Work is what a run is doing for the ticket right now (issue #160).
	Work ticketWorkView
	// Resolved tickets (issue #161): the submitter's confirm form and when
	// the ticket closes by itself.
	ConfirmForm formData
	CloseDue    *time.Time
	// Scope is the ticket's scope check (issue #176), nil when it had none;
	// its reason is for administrators only. ScopeChange is the context
	// change that followed an approval (administrators only).
	Scope       *store.TicketScope
	ScopeChange *store.ScopeChange
	DeclineForm formData
	// CanRerun: an administrator may start the ticket's workflow again
	// (issue #190).
	CanRerun    bool
	FollowupMax int
	// Mine: the person looking at it submitted it (issue #195), so their
	// answers and confirmation are on its portal page.
	Mine bool
}

// ticketDetail loads a ticket page: the administrators' view, or with admin
// false the submitter's on the portal, which an administrator gets too for
// their own ticket (issue #195).
func (s *Server) ticketDetail(r *http.Request, t store.Ticket, f formData, admin bool) (ticketDetail, error) {
	cs, err := s.store.ListTicketComments(r.Context(), t.ID)
	if err != nil {
		return ticketDetail{}, err
	}
	images, err := s.store.ListTicketImages(r.Context(), t.ID)
	if err != nil {
		return ticketDetail{}, err
	}
	if f.Values == nil {
		f = formData{Values: url.Values{}, Errors: formErrors{}}
	}
	d := ticketDetail{Ticket: t, Comments: cs, Statuses: store.TicketStatuses, Priorities: store.TicketPriorities,
		Types: store.TicketTypes, Form: f, CanMirror: s.canMirrorTicket(r.Context(), t), Images: images,
		AnswerForm: formData{Values: url.Values{}, Errors: formErrors{}}, Change: s.ticketChangeOf(r.Context(), t),
		ConfirmForm: emptyForm(), CloseDue: ticketCloseDue(t), DeclineForm: emptyForm(), FollowupMax: ticketFollowupMax,
		Mine: sessionFrom(r.Context()).submitted(t)}
	if d.Work, err = s.ticketWork(r, t, admin); err != nil {
		return d, err
	}
	if err := s.loadTicketScope(r.Context(), &d, admin); err != nil {
		return d, err
	}
	if admin {
		d.CanRerun = s.ticketRerunBlocked(r.Context(), t) == ""
	}
	rounds, err := s.store.ListTicketQuestions(r.Context(), t.ID)
	if err != nil {
		return d, err
	}
	for i, q := range rounds {
		if i == len(rounds)-1 {
			d.Questions = &rounds[i]
			d.CanAnswer = q.Pending() && ticketActive(t)
		} else if q.Asked() {
			d.EarlierQuestions = append(d.EarlierQuestions, q)
		}
	}
	return d, nil
}

func (s *Server) ticketFromPath(w http.ResponseWriter, r *http.Request) (store.Ticket, bool) {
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
	return t, true
}

func (s *Server) handleTicket(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	d, err := s.ticketDetail(r, t, formData{}, true)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "ticket", "tickets", "Ticket #"+itoa64(t.ID), d)
}

func (s *Server) handleTicketTriage(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	st, pr, ty := r.PostFormValue("status"), r.PostFormValue("priority"), r.PostFormValue("type")
	if !store.ValidTicketStatus(st) || !store.ValidTicketPriority(pr) || !store.ValidTicketType(ty) {
		s.errorPage(w, r, http.StatusUnprocessableEntity, "Choose a status, priority and type from the lists.")
		return
	}
	if err := s.store.UpdateTicketTriage(r.Context(), t.ID, st, pr, ty); err != nil {
		s.storeError(w, r, err)
		return
	}
	if st != t.Status {
		_ = s.syncTicketState(r.Context(), t.ID) // failures are recorded on the ticket
	}
	_ = s.store.AddProjectEvent(r.Context(), t.ProjectID, "info", "ticket.updated",
		"Ticket #"+itoa64(t.ID)+" in \""+t.ProjectName+"\": "+st+", "+pr+" priority, "+ty)
	s.setFlash(w, r, "ok", "Ticket updated.")
	s.redirect(w, r, "/tickets/"+itoa64(t.ID))
}

// commentForm validates a ticket comment.
func commentForm(r *http.Request) (formData, string) {
	f := newForm(r)
	return f, f.text("body", "Comment", true, 20000)
}

func (s *Server) handleTicketComment(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	f, body := commentForm(r)
	if f.Errors.any() {
		d, err := s.ticketDetail(r, t, f, true)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.page(w, r, http.StatusUnprocessableEntity, "ticket", "tickets", "Ticket #"+itoa64(t.ID), d)
		return
	}
	if _, err := s.store.AddTicketComment(r.Context(), store.TicketComment{TicketID: t.ID, Author: "Administrator", Body: body}); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.mirrorComment(r.Context(), t.ID, "Administrator", body)
	s.setFlash(w, r, "ok", "Comment added.")
	s.redirect(w, r, "/tickets/"+itoa64(t.ID))
}

func (s *Server) handleTicketDelete(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteTicket(r.Context(), t.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), t.ProjectID, "warn", "ticket.deleted", "Ticket #"+itoa64(t.ID)+" in \""+t.ProjectName+"\" deleted")
	s.setFlash(w, r, "ok", "Ticket deleted.")
	s.redirect(w, r, "/projects/"+itoa64(t.ProjectID)+"/tickets")
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }
