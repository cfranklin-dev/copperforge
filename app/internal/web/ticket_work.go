package web

import (
	"errors"
	"net/http"

	"copperforge/internal/deploy"
	"copperforge/internal/engine"
	"copperforge/internal/forge"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// Agent status on the ticket pages (issue #160): while a run works on a
// ticket, both ticket pages show what it is doing and refresh it every few
// seconds. The submitter sees only a generic phase derived from the run's
// state, the step kind and the name of the tool called last; never agent
// text, file names, run IDs, workflow or step names. Administrators also
// see the run, step, agent and latest action summary.

// ticketWorkPoll is how often the ticket pages refresh the status.
const ticketWorkPoll = "every 4s"

// ticketWorkView is the ticket-work partial's data.
type ticketWorkView struct {
	URL    string // the fragment polled
	Active bool   // the ticket is open or in progress: keep polling
	Admin  bool
	Work   *store.TicketWork // nil when no run works on the ticket
	Phase  string
	Poll   string
}

// ticketPhase is the submitter-facing description of work in progress.
func ticketPhase(w store.TicketWork) string {
	switch {
	case w.RunStatus == store.RunQueued:
		return "Queued: work starts shortly"
	case w.RunStatus == store.RunAwaitingApproval || w.StepStatus == store.StepAwaitingApproval:
		return "Waiting for the team to review the work"
	case w.StepName == "":
		return "Working on it"
	}
	switch w.StepKind {
	case "commit":
		return "Saving the changes"
	case "merge":
		return "Merging the changes"
	case "close_ticket":
		return "Wrapping up"
	case "workflows":
		return "Working on it"
	}
	switch name := w.LastTool; {
	case name == "":
		return "Getting started"
	case name == repotools.ListFiles || name == repotools.ReadFile || name == repotools.SearchFiles || forge.IsTool(name):
		return "Reading the code"
	case name == repotools.WriteFile || name == repotools.DeleteFile || name == downloadTool || name == saveImageTool:
		return "Editing files"
	case name == engine.TicketImageTool:
		return "Looking at your images"
	case name == deploy.DevNodeCheck:
		return "Checking the test version"
	case name == deployDevTool:
		return "Deploying a test version"
	}
	return "Working on it"
}

// ticketWork builds the status for a ticket's pages.
func (s *Server) ticketWork(r *http.Request, t store.Ticket, admin bool) (ticketWorkView, error) {
	v := ticketWorkView{Active: ticketActive(t), Admin: admin, Poll: ticketWorkPoll}
	if admin {
		v.URL = "/tickets/" + itoa64(t.ID) + "/work"
	} else {
		v.URL = "/portal/tickets/" + itoa64(t.ID) + "/work"
	}
	if !v.Active {
		return v, nil
	}
	w, err := s.store.ActiveTicketWork(r.Context(), t.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return v, nil
	case err != nil:
		return v, err
	}
	v.Work, v.Phase = &w, ticketPhase(w)
	return v, nil
}

func (s *Server) renderTicketWork(w http.ResponseWriter, r *http.Request, t store.Ticket, admin bool) {
	v, err := s.ticketWork(r, t, admin)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	page := "portal_ticket"
	if admin {
		page = "ticket"
	}
	s.fragment(w, r, http.StatusOK, page, "ticket-work", v)
}

func (s *Server) handleTicketWork(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	s.renderTicketWork(w, r, t, true)
}

func (s *Server) handlePortalTicketWork(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	t, ok := s.portalTicket(w, r, sess)
	if !ok {
		return
	}
	s.renderTicketWork(w, r, t, false)
}
