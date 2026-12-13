package web

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"copperforge/internal/store"
)

// The project page is split into tabs (issue #31), each its own URL so
// links, reloads and the back button work without JavaScript:
//
//	/projects/{id}            Info & Status
//	/projects/{id}/docs       Docs (issue #105)
//	/projects/{id}/tickets    Tickets (filters as query parameters)
//	/projects/{id}/workflows  Workflows with their status
//	/projects/{id}/branches   Unmerged branches (issue #35)
//	/projects/{id}/dev        Dev & sandbox: dev server (issue #71) and sandbox
//	                          settings (issue #97), combined by issue #108;
//	                          /projects/{id}/sandbox redirects here (devtab.go)
//	/projects/{id}/docker     Container template compiled to docker compose (issue #143)
//	/projects/{id}/env        The dev and prod .env files (issue #183)
//	/projects/{id}/deploy     Dev/prod branches and deployments (issue #111)
//	/projects/{id}/cost       Cost estimate (issue #104)
//	/projects/{id}/git        Git configuration
//	/projects/{id}/logs       Logs

// projectTab is one entry of the tab bar.
type projectTab struct{ Key, Label, Path string }

var projectTabs = []projectTab{
	{"info", "Info & Status", ""},
	{"docs", "Docs", "/docs"},
	{"tickets", "Tickets", "/tickets"},
	{"workflows", "Workflows", "/workflows"},
	{"branches", "Branches", "/branches"},
	{"docker", "Docker", "/docker"},
	{"env", ".env", "/env"},
	{"deploy", "Deploy", "/deploy"},
	{"cost", "Cost", "/cost"},
	{"git", "Git configuration", "/git"},
	{"logs", "Logs", "/logs"},
}

type projectDetail struct {
	Project store.Project
	Tab     string
	Tabs    []projectTab
	URLs    []envURLs // the app's addresses next to the title (issue #163)
	// Import is the unfinished import of a project made with the import
	// wizard (issue #170); nil once confirmed or for other projects.
	Import *store.ProjectImport

	// Info & Status
	Active       []store.ActiveWork
	Working      []store.WorkingAgent // agent steps running now (issue #63)
	Agents       []string
	LastChange   *lastChange
	TicketCounts map[string]int
	OpenTickets  int                 // open or in progress
	ScopeChanges []store.ScopeChange // open and accepted (issue #176)
	Wizard       bool                // made with the new-project wizard: link its setup page (issue #125)

	// Docs (issue #105)
	Docs docsTab

	// Workflows
	Workflows []store.Workflow
	Notify    notifyView   // run notifications (issue #91)
	Spend     projectSpend // spend cap (issue #92)

	// Branches
	Branches branchesTab

	// Docker: the container template (issue #143)
	Docker dockerTab

	// .env files (issue #183)
	Env envTab

	// Deploy (issue #111)
	Deploy deployTab

	// Cost (issue #104)
	Cost costTab

	// Git configuration
	Repo repoPanel
	Sync syncPanel // automatic sync card on the Git tab (issue #141)

	// Tickets
	Tickets        ticketsData
	TicketTriggers []ticketTriggerRow // issue #34; Workflows holds the choices

	// Logs
	Events []store.Event
	Runs   []store.Run

	// Logs tab filters (issue #96)
	LogLevel  string
	LogFilter actorFilter
}

// lastChange summarises the project's most recent successful run.
type lastChange struct {
	Run       store.Run
	StepName  string
	AgentName string
	Summary   string
	Truncated bool
	Steps     int
}

const lastChangeSummaryChars = 1200

func (s *Server) loadProjectTab(w http.ResponseWriter, r *http.Request, tab string) (projectDetail, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return projectDetail{}, false
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return projectDetail{}, false
	}
	return projectDetail{Project: p, Tab: tab, Tabs: projectTabs}, true
}

func (s *Server) renderProjectTab(w http.ResponseWriter, r *http.Request, d projectDetail) {
	s.renderProjectTabStatus(w, r, d, http.StatusOK)
}

// renderProjectTabStatus renders a project tab with an HTTP status (422
// for a form with errors).
func (s *Server) renderProjectTabStatus(w http.ResponseWriter, r *http.Request, d projectDetail, status int) {
	d.URLs = s.projectURLs(r.Context(), d.Project.ID)
	if imp, err := s.store.GetImport(r.Context(), d.Project.ID); err == nil && imp.Locked {
		d.Import = &imp
	}
	title := d.Project.Name
	for _, t := range projectTabs {
		if t.Key == d.Tab && t.Key != "info" {
			title += " · " + t.Label
		}
	}
	s.page(w, r, status, "project", "projects", title, d)
}

// loadAgentsAtWork fills the "Agents at work" card of the Info & Status tab.
func (s *Server) loadAgentsAtWork(r *http.Request, d *projectDetail) error {
	ctx := r.Context()
	var err error
	if d.Active, err = s.store.ProjectActiveWork(ctx, d.Project.ID); err != nil {
		return err
	}
	if d.Working, err = s.store.ProjectWorkingAgents(ctx, d.Project.ID); err != nil {
		return err
	}
	d.Agents, err = s.store.ProjectAgents(ctx, d.Project.ID)
	return err
}

// handleProjectAgents renders the "Agents at work" card alone; the card
// polls it to keep each agent's latest action summary current (issue #63).
func (s *Server) handleProjectAgents(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "info")
	if !ok {
		return
	}
	if err := s.loadAgentsAtWork(r, &d); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, r, http.StatusOK, "project", "agents-at-work", d)
}

func (s *Server) handleProject(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "info")
	if !ok {
		return
	}
	ctx := r.Context()
	var err error
	if err := s.loadAgentsAtWork(r, &d); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.TicketCounts, err = s.store.TicketCounts(ctx, d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	d.OpenTickets = d.TicketCounts["open"] + d.TicketCounts["in_progress"]
	if d.ScopeChanges, err = s.store.ListScopeChanges(r.Context(), d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	// Docs runs (issue #105) follow every merge; the change they document
	// is the one to show.
	runs, err := s.store.ListRuns(ctx, store.RunFilter{ProjectID: d.Project.ID, Status: store.RunSucceeded, Limit: 10})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for len(runs) > 0 && isDocsRun(runs[0]) {
		runs = runs[1:]
	}
	if len(runs) > 0 {
		lc := &lastChange{Run: runs[0]}
		steps, err := s.store.ListRunSteps(ctx, runs[0].ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		// The last agent step that produced output usually holds the result
		// (a review, a summary, the final implementation notes).
		for i := len(steps) - 1; i >= 0; i-- {
			st := steps[i]
			if st.Status == store.StepSucceeded {
				lc.Steps++
			}
			if lc.StepName == "" && !st.NoModel() && st.Status == store.StepSucceeded && strings.TrimSpace(st.Output) != "" {
				lc.StepName, lc.AgentName = st.Name, st.AgentName
				lc.Summary = strings.TrimSpace(st.Output)
				if utf8.RuneCountInString(lc.Summary) > lastChangeSummaryChars {
					lc.Summary, lc.Truncated = string([]rune(lc.Summary)[:lastChangeSummaryChars]), true
				}
			}
		}
		d.LastChange = lc
	}
	if _, err := s.store.GlobalWorkflow(r.Context(), d.Project.ID, store.GlobalBuild); err == nil {
		d.Wizard = true
	}
	s.renderProjectTab(w, r, d)
}

func (s *Server) handleProjectTickets(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "tickets")
	if !ok {
		return
	}
	q := parseTicketQuery(r)
	q.ProjectID = d.Project.ID
	tickets, err := s.listTickets(r, q)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	q.ProjectID = 0 // fixed by the path, not a filter
	if d.TicketTriggers, d.Workflows, err = s.loadTicketTriggers(r.Context(), d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Tickets = ticketsData{Filters: newTicketFilters(q, "/projects/"+itoa64(d.Project.ID)+"/tickets", nil), Tickets: tickets}
	s.renderProjectTab(w, r, d)
}

func (s *Server) handleProjectWorkflows(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "workflows")
	if !ok {
		return
	}
	var err error
	if d.Workflows, err = s.store.ListWorkflows(r.Context(), d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Notify, err = s.loadNotifyView(r.Context(), d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Active, err = s.store.ProjectActiveWork(r.Context(), d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTab(w, r, d)
}

func (s *Server) handleProjectGit(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "git")
	if !ok {
		return
	}
	d.Repo = s.repoPanel(d.Project, "", "")
	d.Sync = s.syncPanel(r, d.Project)
	s.renderProjectTab(w, r, d)
}

func (s *Server) handleProjectLogs(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "logs")
	if !ok {
		return
	}
	level := r.URL.Query().Get("level")
	if level != "info" && level != "warn" && level != "error" {
		level = ""
	}
	var err error
	if d.LogFilter, err = s.eventActorFilter(r, d.Project.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	d.LogLevel = level
	if d.Events, err = s.store.ListEvents(r.Context(), store.EventFilter{ProjectID: d.Project.ID, Level: level, Actor: d.LogFilter.Actor, Limit: 200}); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Runs, err = s.store.ListRuns(r.Context(), store.RunFilter{ProjectID: d.Project.ID, Limit: 20}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTab(w, r, d)
}
