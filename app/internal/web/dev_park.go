package web

import (
	"bytes"
	"context"
	"fmt"

	"copperforge/internal/deploy"
	"copperforge/internal/store"
)

// Parking dev (issue #162): when a prod deployment succeeds and prod's
// branch tip is dev's, dev runs nothing prod does not, so its app is
// stopped on the dev node (deploy.AppStopScript, as coppersmith) and the
// dev environment's tunnel routes are left out of the node's tunnel (the
// route rows and their settings stay). The next dev deployment unparks
// before it runs, so its routes and health check work again. Dev and prod
// are always different nodes (a node has one role), so this never touches
// prod.

// parkNote is the DNS note of a parked dev route.
const parkNote = "dev is stopped while it runs the same commit as prod; the next dev deployment restores the route"

// offNote is the DNS note of a route whose app is turned off (issue #194).
const offNote = "the app is turned off; turning it on or redeploying it restores the route"

// routeStopped says why a tunnel route is left out of its tunnel: its app is
// turned off, or it is a parked dev app. "" means it is served.
func (s *Server) routeStopped(ctx context.Context, r store.TunnelRoute) string {
	if !r.App() {
		return ""
	}
	cfg, err := s.store.GetDeployConfig(ctx, r.ProjectID)
	switch {
	case err != nil:
		return ""
	case cfg.Off(r.Env):
		return offNote
	case cfg.Stopped(r.Env):
		return parkNote
	}
	return ""
}

// parkDevIfSame parks dev after the prod deployment d succeeded, when the
// dev and prod branch tips are both d's commit. Problems are logged on the
// project and leave dev running.
func (s *Server) parkDevIfSame(ctx context.Context, p store.Project, d store.Deployment) {
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil || cfg.DevParked || cfg.DevOff || cfg.DevWanted || cfg.DevNodeID == 0 || cfg.Target != store.TargetNode {
		return
	}
	if _, err := s.store.LastDeployed(ctx, p.ID, store.EnvDev); err != nil {
		return // nothing deployed to dev: nothing to stop
	}
	st, err := s.repos.ProdStatusWait(ctx, p.ID, cfg.ProdBranch)
	if err != nil || st.DevTip == "" || st.DevTip != st.ProdTip || st.ProdTip != d.Commit {
		return
	}
	s.parkDev(ctx, p, cfg, fmt.Sprintf("Dev runs the same commit as prod (%s)", shortSHA(d.Commit)), "park-"+itoa64(d.ID))
}

// parkDev stops the dev app, marks dev parked and takes its tunnel routes
// out; why starts the project event. Problems are logged on the project
// and leave dev as it was.
func (s *Server) parkDev(ctx context.Context, p store.Project, cfg store.DeployConfig, why, execID string) {
	dir := store.AppDirName(cfg.DeployDir, p.Name)
	var out bytes.Buffer
	done, err := s.deployer.Nodes.Exec(ctx, cfg.DevNodeID, deploy.AppStopExec(execID+"-"+randomToken(6), dir), &out)
	switch {
	case err != nil:
		_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.dev_park_failed", why+", but the dev app could not be stopped: "+err.Error())
		return
	case done.Exit != 0 || done.Error != "":
		_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.dev_park_failed",
			why+", but the dev app could not be stopped: "+lastLines(done.Output+"\n"+done.Error, 3))
		return
	}
	if err := s.store.SetDevParked(ctx, p.ID, true); err != nil {
		s.log.Warn("park dev", "project", p.ID, "err", err)
		return
	}
	msg := why + ": stopped the dev app on its node"
	if err := s.applyTunnel(ctx, cfg.DevNodeID); err != nil {
		msg += "; removing its tunnel routes failed: " + err.Error()
	} else {
		msg += " and left its tunnel routes out until the next dev deployment"
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.dev_parked", msg)
}

// reparkDev parks dev again after a dev deployment that started while it
// was parked did not succeed: the app is still stopped, so its routes must
// not come back (issue #162).
func (s *Server) reparkDev(ctx context.Context, p store.Project, d store.Deployment) {
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil || cfg.DevParked || cfg.DevNodeID == 0 {
		return
	}
	s.parkDev(ctx, p, cfg, fmt.Sprintf("Dev deployment #%d did not succeed while dev was stopped", d.ID), "repark-"+itoa64(d.ID))
}

// unparkDev brings a parked dev's tunnel routes back before a dev
// deployment runs (the deployment starts the app again; reparkDev undoes
// this when it fails). It reports whether dev was parked.
func (s *Server) unparkDev(ctx context.Context, projectID int64) bool {
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil || !cfg.DevParked {
		return false
	}
	if err := s.store.SetDevParked(ctx, projectID, false); err != nil {
		s.log.Warn("unpark dev", "project", projectID, "err", err)
		return false
	}
	msg := "A dev deployment starts: dev's tunnel routes are back"
	if cfg.DevNodeID != 0 {
		if err := s.applyTunnel(ctx, cfg.DevNodeID); err != nil {
			msg = "A dev deployment starts, but restoring dev's tunnel routes failed: " + err.Error()
		}
	}
	_ = s.store.AddProjectEvent(ctx, projectID, "info", "deploy.dev_unparked", msg)
	return true
}
