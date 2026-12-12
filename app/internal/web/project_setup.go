package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/store"
)

// Setup page of a project made with the new-project wizard (issue #125):
// it follows the Initial build run and the dev deployment its merge
// starts, shows the dev link when the app is up, and lets the
// administrator give portal users access to the project.

// Setup states, in order.
const (
	setupNoBuild      = "no_build"      // no Initial build run (it could not be started)
	setupBuilding     = "building"      // the build run is queued or running
	setupBuildFailed  = "build_failed"  // failed, canceled or rejected
	setupDeploysOff   = "deploys_off"   // built, but deployments are off (instance or project)
	setupNoDevNode    = "no_dev_node"   // built, but no dev node was picked
	setupDeployWait   = "deploy_wait"   // built; the dev deployment has not started yet
	setupDeploying    = "deploying"     // the dev deployment runs (review, deploy, verify)
	setupDeployFailed = "deploy_failed" // failed or canceled
	setupBlocked      = "blocked"       // the security review blocked it
	setupLive         = "live"          // deployed to the dev node
	// setupDeployGrace is how long after the build the page waits for the
	// dev deployment to appear before saying it did not start.
	setupDeployGrace = 3 * time.Minute
)

type setupView struct {
	Project store.Project
	Run     *store.Run
	State   string
	Deploy  *store.Deployment
	DevNode string
	DevURL  string
	Stalled bool // no dev deployment long after the build
	Users   []store.User
	Members map[int64]bool
}

// Final reports whether the page stops polling.
func (v setupView) Final() bool {
	switch v.State {
	case setupBuilding, setupDeploying:
		return false
	case setupDeployWait:
		return v.Stalled
	}
	return true
}

func (s *Server) loadSetup(ctx context.Context, p store.Project) (setupView, error) {
	v := setupView{Project: p, State: setupNoBuild, Members: map[int64]bool{}}
	wf, err := s.store.GlobalWorkflow(ctx, p.ID, store.GlobalBuild)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return v, err
	}
	if err == nil {
		runs, err := s.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID, Limit: 1})
		if err != nil {
			return v, err
		}
		if len(runs) > 0 {
			v.Run = &runs[0]
		}
	}
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return v, err
	}
	for _, u := range users {
		if u.Admin {
			continue
		}
		v.Users = append(v.Users, u)
		for _, id := range u.ProjectIDs {
			if id == p.ID {
				v.Members[u.ID] = true
			}
		}
	}
	if v.Run == nil {
		return v, nil
	}
	switch v.Run.Status {
	case store.RunSucceeded:
	case store.RunFailed, store.RunCanceled:
		v.State = setupBuildFailed
		return v, nil
	default:
		v.State = setupBuilding
		return v, nil
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		return v, err
	}
	switch {
	case cfg.DevNodeID == 0 || cfg.Target != store.TargetNode:
		v.State = setupNoDevNode
		return v, nil
	case !s.deploymentsOn(ctx, cfg):
		v.State = setupDeploysOff
		return v, nil
	}
	n, err := s.store.GetNode(ctx, cfg.DevNodeID)
	if err == nil {
		v.DevNode = n.Name
		v.DevURL = devAppURL(cfg, n)
	}
	v.State = setupDeployWait
	deps, err := s.store.ListDeployments(ctx, p.ID, 10)
	if err != nil {
		return v, err
	}
	for i := range deps {
		d := deps[i]
		if d.Env == store.EnvDev && !d.CreatedAt.Before(v.Run.CreatedAt) {
			v.Deploy = &d
			break
		}
	}
	if v.Deploy == nil {
		v.Stalled = v.Run.FinishedAt != nil && time.Since(*v.Run.FinishedAt) > setupDeployGrace
		return v, nil
	}
	switch v.Deploy.Status {
	case store.DeploySucceeded:
		v.State = setupLive
	case store.DeployBlocked:
		v.State = setupBlocked
	case store.DeployFailed, store.DeployCanceled:
		v.State = setupDeployFailed
	default:
		v.State = setupDeploying
	}
	return v, nil
}

// devAppURL is where the dev deployment can be opened: the dev health
// check's origin when one is set, otherwise the node's address (the IP it
// enrolled from, or its hostname) with the dev port.
func devAppURL(cfg store.DeployConfig, n store.Node) string {
	if u, err := url.Parse(cfg.DevHealthURL); err == nil && cfg.DevHealthURL != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host + "/"
	}
	host := n.EnrollIP
	if host == "" {
		host = n.Hostname
	}
	if host == "" {
		return ""
	}
	port := cfg.PortFor(store.EnvDev)
	hostPort := net.JoinHostPort(host, strconv.Itoa(port))
	if port == 80 { // the default port is left out
		hostPort = host
		if strings.Contains(host, ":") {
			hostPort = "[" + host + "]"
		}
	}
	return "http://" + hostPort + "/"
}

func (s *Server) setupProject(w http.ResponseWriter, r *http.Request) (store.Project, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return store.Project{}, false
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return p, false
	}
	return p, true
}

func (s *Server) handleProjectSetup(w http.ResponseWriter, r *http.Request) {
	p, ok := s.setupProject(w, r)
	if !ok {
		return
	}
	v, err := s.loadSetup(r.Context(), p)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "project_setup", "projects", "Setting up "+p.Name, v)
}

// handleProjectSetupStatus is the polled status card.
func (s *Server) handleProjectSetupStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.setupProject(w, r)
	if !ok {
		return
	}
	v, err := s.loadSetup(r.Context(), p)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, r, http.StatusOK, "project_setup", "setup-status", v)
}

// handleProjectSetupMembers sets which portal users are members.
func (s *Server) handleProjectSetupMembers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.setupProject(w, r)
	if !ok {
		return
	}
	_ = r.ParseForm()
	var ids []int64
	for _, v := range r.PostForm["user"] {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			s.errorPage(w, r, http.StatusBadRequest, "Invalid user.")
			return
		}
		ids = append(ids, id)
	}
	if err := s.store.SetPortalMembers(r.Context(), p.ID, ids); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "project.members",
		fmt.Sprintf("Portal access to project %q set for %d user(s)", p.Name, len(ids)))
	s.setFlash(w, r, "ok", "Portal access saved.")
	s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/setup")
}
