package web

import (
	"net/http"
	"strconv"

	"copperforge/internal/store"
)

type dashboardData struct {
	Stats       store.RunStats
	Awaiting    []approvalRow // the first of everything that waits for an administrator
	MoreWaiting int           // how many more there are
	Recent      []store.Run
	Events      []store.Event
	HasProjects bool
	HasWorkflow bool
	HasAPIKey   bool
}

// dashboardApprovals is how many waiting approvals the dashboard lists.
const dashboardApprovals = 10

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var d dashboardData
	var err error
	if d.Stats, err = s.store.GetRunStats(ctx); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Awaiting, err = s.approvals(ctx, 0); err != nil {
		s.serverError(w, r, err)
		return
	}
	if n := len(d.Awaiting); n > dashboardApprovals {
		d.Awaiting, d.MoreWaiting = d.Awaiting[:dashboardApprovals], n-dashboardApprovals
	}
	if d.Recent, err = s.store.ListRuns(ctx, store.RunFilter{Limit: 10}); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Events, err = s.store.ListEvents(ctx, store.EventFilter{Limit: 10}); err != nil {
		s.serverError(w, r, err)
		return
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.HasProjects = len(projects) > 0
	for _, p := range projects {
		if p.WorkflowCount > 0 {
			d.HasWorkflow = true
		}
	}
	key, _ := s.APIKey(ctx)
	d.HasAPIKey = key != ""
	s.page(w, r, http.StatusOK, "dashboard", "dashboard", "Dashboard", d)
}

type activityData struct {
	Events []store.Event
	Level  string
	Before int64
	Next   int64
	Filter actorFilter // issue #96
}

// actorFilter is the "acted by" choice on the activity log and the project
// Logs tab (issue #96).
type actorFilter struct {
	Actor  string // the filter key, "" = everyone
	Actors []store.EventActor
}

// eventActorFilter reads ?actor= and lists the actors to choose from.
func (s *Server) eventActorFilter(r *http.Request, projectID int64) (actorFilter, error) {
	f := actorFilter{Actor: r.URL.Query().Get("actor")}
	var err error
	if f.Actors, err = s.store.EventActors(r.Context(), projectID); err != nil {
		return f, err
	}
	valid := f.Actor == store.ActorSystem
	for _, a := range f.Actors {
		valid = valid || a.Key == f.Actor
	}
	if !valid {
		f.Actor = ""
	}
	return f, nil
}

const eventsPerPage = 100

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	level := q.Get("level")
	if level != "info" && level != "warn" && level != "error" {
		level = ""
	}
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	af, err := s.eventActorFilter(r, 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	events, err := s.store.ListEvents(r.Context(), store.EventFilter{Level: level, Actor: af.Actor, BeforeID: before, Limit: eventsPerPage + 1})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := activityData{Level: level, Before: before, Filter: af}
	if len(events) > eventsPerPage {
		events = events[:eventsPerPage]
		d.Next = events[len(events)-1].ID
	}
	d.Events = events
	s.page(w, r, http.StatusOK, "activity", "activity", "Activity", d)
}
