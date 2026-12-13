package web

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"copperforge/internal/store"
)

// The Projects list (issue #194): one row per project with the columns the
// administrator chose for their account. The table polls itself; everything
// in it comes from the database, never from a repository or a node.

// projectColumn is a column of the Projects list.
type projectColumn struct{ Key, Label, Hint string }

var projectColumns = []projectColumn{
	{"health", "Health", "whether prod and dev answer, and what needs you"},
	{"tunnel", "Tunnel URLs", "only while they answer"},
	{"local", "Local URLs", "only while they answer"},
	{"agent", "Agent action", "what is being worked on right now"},
	{"tickets", "Tickets", "open tickets, with a New ticket button"},
	{"actions", "Actions", "redeploy, troubleshoot, turn prod or dev off"},
	{"repo", "Repository", ""},
	{"branch", "Branch", ""},
	{"workflows", "Workflows", "how many the project has"},
}

// standardColumns is the list an administrator who chose nothing sees.
var standardColumns = []string{"health", "tunnel", "local", "agent", "tickets", "actions"}

// nameColumn is always shown and always saved, so a choice of no other
// column differs from no choice.
const nameColumn = "name"

// columnSet is which columns are shown.
type columnSet map[string]bool

func columnsOf(saved string) columnSet {
	keys := standardColumns
	if saved != "" {
		keys = strings.Split(saved, ",")
	}
	out := columnSet{}
	for _, c := range projectColumns {
		out[c.Key] = slices.Contains(keys, c.Key)
	}
	return out
}

// appRow is one environment's app on the Projects list.
type appRow struct {
	Env           string
	Label         string // its state in words
	Tone          string // the badge's status tone
	Why           string // more about the state, for the title
	Since         *time.Time
	Alert         bool // prod is meant to run and does not answer
	Tunnel, Local []store.AppURL
	Deployed      bool              // there is an app on the node
	Busy          bool              // a deployment of the project runs
	Stopped       bool              // offer Turn on instead of Turn off
	Failed        *store.Deployment // the deployment to troubleshoot, when something is wrong
}

// projectRow is one project on the list.
type projectRow struct {
	store.Project
	Cols      columnSet
	Locked    bool // being imported or reconciled: no turning off or on
	Apps      []appRow
	Approvals int
	Working   []store.WorkingAgent
	Active    []store.ActiveWork
	Tickets   int
}

type projectsData struct {
	Projects []projectRow
	Forgejo  bool // the global Forgejo integration is configured (issue #27)
	Columns  []projectColumn
	Cols     columnSet
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	saved, err := s.store.ProjectColumns(ctx, sessionFrom(ctx).UserID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := projectsData{Columns: projectColumns, Cols: columnsOf(saved)}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f, err := s.store.Forgejo(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Forgejo = f.Enabled()
	waiting := map[int64]int{}
	if d.Cols["health"] {
		as, err := s.store.PendingApprovals(ctx, 0)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		for _, a := range as {
			waiting[a.ProjectID]++
		}
	}
	for _, p := range projects {
		row, err := s.projectRow(ctx, p, d.Cols)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		row.Approvals = waiting[p.ID]
		d.Projects = append(d.Projects, row)
	}
	s.page(w, r, http.StatusOK, "projects", "projects", "Projects", d)
}

// projectRow loads what the shown columns need.
func (s *Server) projectRow(ctx context.Context, p store.Project, cols columnSet) (projectRow, error) {
	row := projectRow{Project: p, Cols: cols}
	var err error
	if cols["health"] || cols["tunnel"] || cols["local"] || cols["actions"] {
		row.Locked = s.store.ImportLocked(ctx, p.ID)
		if row.Apps, err = s.projectApps(ctx, p.ID, time.Now()); err != nil {
			return row, err
		}
	}
	if cols["agent"] {
		if row.Working, err = s.store.ProjectWorkingAgents(ctx, p.ID); err != nil {
			return row, err
		}
		if len(row.Working) == 0 {
			if row.Active, err = s.store.ProjectActiveWork(ctx, p.ID); err != nil {
				return row, err
			}
		}
	}
	if cols["tickets"] {
		n, err := s.store.TicketCounts(ctx, p.ID)
		if err != nil {
			return row, err
		}
		row.Tickets = n["open"] + n["in_progress"]
	}
	return row, nil
}

// projectApps describes a project's prod and dev apps; an environment
// without a node is left out, and so is everything while deployments are off.
func (s *Server) projectApps(ctx context.Context, projectID int64, now time.Time) ([]appRow, error) {
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if cfg.Target != store.TargetNode || !s.deploymentsOn(ctx, cfg) {
		return nil, nil
	}
	busy, err := s.store.DeploymentActive(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var out []appRow
	for _, env := range []string{store.EnvProd, store.EnvDev} {
		nodeID := cfg.NodeFor(env)
		if nodeID == 0 {
			continue
		}
		a := appRow{Env: env, Busy: busy, Stopped: cfg.Stopped(env)}
		if a.Deployed, err = s.store.DeployedTo(ctx, projectID, env, nodeID); err != nil {
			return nil, err
		}
		last, err := s.store.LatestDeployment(ctx, projectID, env)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		failed := last.Status == store.DeployFailed
		h, err := s.store.GetAppHealth(ctx, projectID, env)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		fresh := err == nil && now.Sub(h.CheckedAt) <= healthFresh
		switch {
		case last.Active():
			a.Label, a.Tone = last.Status, store.RunRunning
		case cfg.Off(env):
			a.Label, a.Tone, a.Why = "turned off", store.RunCanceled, "Off until you turn it on or redeploy it"
		case !a.Deployed && failed:
			a.Label, a.Tone = "deployment failed", store.RunFailed
		case !a.Deployed:
			a.Label, a.Tone = "not deployed", store.RunCanceled
		case a.Stopped:
			a.Label, a.Tone, a.Why = "stopped", store.RunCanceled, "Dev is stopped while it runs the same commit as prod"
		case fresh && h.State == store.HealthUp:
			a.Label, a.Tone = "online", store.RunSucceeded
		case fresh && h.State == store.HealthDown:
			a.Label, a.Tone, a.Why, a.Since = "not answering", store.RunFailed, h.Detail, &h.ChangedAt
			a.Alert = env == store.EnvProd
		default:
			a.Label, a.Tone, a.Why = "checking", store.RunQueued, "Checked about once a minute"
		}
		if a.Deployed && !a.Stopped && fresh {
			a.Tunnel, a.Local = onlineURLs(h, s.store.EnvAddresses(ctx, projectID, env), now)
		}
		if last.ID != 0 && !last.Active() && (failed || fresh && h.State == store.HealthDown) {
			a.Failed = &last
		}
		out = append(out, a)
	}
	return out, nil
}

// handleProjectColumns saves the signed-in administrator's columns, or goes
// back to the standard set.
func (s *Server) handleProjectColumns(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.errorPage(w, r, http.StatusBadRequest, "The form could not be read.")
		return
	}
	columns := ""
	if r.PostFormValue("standard") == "" {
		keys := []string{nameColumn}
		for _, c := range projectColumns {
			if slices.Contains(r.PostForm["column"], c.Key) {
				keys = append(keys, c.Key)
			}
		}
		columns = strings.Join(keys, ",")
	}
	if err := s.store.SetProjectColumns(r.Context(), sessionFrom(r.Context()).UserID, columns); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.setFlash(w, r, "ok", "Columns saved for your account.")
	s.redirect(w, r, "/projects")
}
