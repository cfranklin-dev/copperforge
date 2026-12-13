package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"

	"copperforge/internal/deploy"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Turning prod or dev off and on (issue #194). Off stops the app's
// containers with a fixed script as coppersmith (data and the managed
// database stay) and takes the environment's tunnel routes out. It stays off,
// also through merges, promotions and pulls (store.ErrEnvOff), until a
// person turns it on or redeploys it. That is what sets it apart from
// parking dev (dev_park.go), which the next dev deployment ends.

// prodOffNote follows a promotion or upload that could not deploy.
const prodOffNote = "Production is turned off, so nothing was deployed: Redeploy prod deploys it and turns it on."

// envTitle is an environment's name in messages.
func envTitle(env string) string {
	if env == store.EnvDev {
		return "Dev"
	}
	return "Production"
}

// powerTarget loads what turning an environment off or on needs, answering
// the request itself when it cannot be done.
func (s *Server) powerTarget(w http.ResponseWriter, r *http.Request, what string) (p store.Project, cfg store.DeployConfig, env, back string, ok bool) {
	env = r.PathValue("env")
	if env != store.EnvProd && env != store.EnvDev {
		s.notFound(w, r)
		return
	}
	d, found := s.loadProjectTab(w, r, "deploy")
	if !found || !s.confirmed(w, r, what) {
		return
	}
	p, back = d.Project, deployURL(d.Project.ID)
	if r.PostFormValue("back") == "projects" {
		back = "/projects"
	}
	refuse := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, back)
	}
	cfg, err := s.store.GetDeployConfig(r.Context(), p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if s.store.ImportLocked(r.Context(), p.ID) {
		refuse("This project is still being imported: confirm the import first.")
		return
	}
	nodeID := cfg.NodeFor(env)
	deployed := false
	if cfg.Target == store.TargetNode && nodeID != 0 {
		if deployed, err = s.store.DeployedTo(r.Context(), p.ID, env, nodeID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if !deployed {
		refuse("Nothing of " + p.Name + " is deployed to " + env + ".")
		return
	}
	return p, cfg, env, back, true
}

// appExec runs a fixed script in an app's directory and turns any failure
// into an error.
func (s *Server) appExec(ctx context.Context, nodeID int64, req nodeproto.AppExec) error {
	var out bytes.Buffer
	done, err := s.deployer.Nodes.Exec(ctx, nodeID, req, &out)
	if err != nil {
		return err
	}
	if done.Exit != 0 || done.Error != "" {
		return errors.New(lastLines(done.Output+"\n"+done.Error, 3))
	}
	return nil
}

const powerBusy = "A deployment, database backup or .env change of this project is running; try again when it ends."

func (s *Server) handleAppOff(w http.ResponseWriter, r *http.Request) {
	p, cfg, env, back, ok := s.powerTarget(w, r, "Turning an app off")
	if !ok {
		return
	}
	defer s.redirect(w, r, back)
	if cfg.Off(env) {
		s.setFlash(w, r, "ok", envTitle(env)+" of "+p.Name+" is already off.")
		return
	}
	if !s.dbLocks.tryLock(p.ID) {
		s.setFlash(w, r, "warn", powerBusy)
		return
	}
	defer s.dbLocks.unlock(p.ID)
	ctx := context.WithoutCancel(r.Context()) // leaving the page must not stop it half way
	// Off first: from here on no automatic deployment starts.
	if err := s.store.SetEnvOff(ctx, p.ID, env, true); errors.Is(err, store.ErrConflict) {
		s.setFlash(w, r, "warn", powerBusy)
		return
	} else if err != nil {
		s.setFlash(w, r, "error", "Turning "+env+" off failed: "+err.Error())
		return
	}
	nodeID := cfg.NodeFor(env)
	if err := s.appExec(ctx, nodeID, deploy.AppStopExec("off-"+randomToken(6), store.AppDirName(cfg.DeployDir, p.Name))); err != nil {
		if rerr := s.store.RestoreEnvOff(ctx, cfg, env); rerr != nil {
			s.log.Error("undo turning an app off", "project", p.ID, "env", env, "err", rerr)
		}
		_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.off_failed", envTitle(env)+" could not be turned off: "+err.Error())
		s.setFlash(w, r, "error", envTitle(env)+" of "+p.Name+" could not be turned off: "+err.Error())
		return
	}
	kind, msg := "ok", envTitle(env)+" of "+p.Name+" is off. It stays off until you turn it on or redeploy it."
	if err := s.applyTunnel(ctx, nodeID); err != nil {
		kind, msg = "warn", msg+" Taking its tunnel routes out failed: "+err.Error()
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.off", envTitle(env)+" was turned off: its containers are stopped and its tunnel routes are left out")
	s.setFlash(w, r, kind, msg)
}

func (s *Server) handleAppOn(w http.ResponseWriter, r *http.Request) {
	p, cfg, env, back, ok := s.powerTarget(w, r, "Turning an app on")
	if !ok {
		return
	}
	defer s.redirect(w, r, back)
	if !cfg.Stopped(env) {
		s.setFlash(w, r, "ok", envTitle(env)+" of "+p.Name+" is already on.")
		return
	}
	if !s.dbLocks.tryLock(p.ID) {
		s.setFlash(w, r, "warn", powerBusy)
		return
	}
	defer s.dbLocks.unlock(p.ID)
	ctx := context.WithoutCancel(r.Context())
	nodeID := cfg.NodeFor(env)
	if err := s.store.SetEnvOff(ctx, p.ID, env, false); errors.Is(err, store.ErrConflict) {
		s.setFlash(w, r, "warn", powerBusy)
		return
	} else if err != nil {
		s.setFlash(w, r, "error", "Turning "+env+" on failed: "+err.Error())
		return
	}
	if err := s.appExec(ctx, nodeID, deploy.AppStartExec("on-"+randomToken(6), store.AppDirName(cfg.DeployDir, p.Name))); err != nil {
		if rerr := s.store.RestoreEnvOff(ctx, cfg, env); rerr != nil {
			s.log.Error("undo turning an app on", "project", p.ID, "env", env, "err", rerr)
		}
		_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.on_failed", envTitle(env)+" could not be turned on: "+err.Error())
		s.setFlash(w, r, "error", envTitle(env)+" of "+p.Name+" could not be turned on: "+err.Error()+". Redeploying it may help.")
		return
	}
	kind, msg := "ok", envTitle(env)+" of "+p.Name+" is on again, as it was last deployed. Redeploy it to bring newer commits."
	if err := s.appTurnedOn(ctx, p.ID, env, nodeID, envTitle(env)+" was turned on again"); err != nil {
		kind, msg = "warn", msg+" Restoring its tunnel routes failed: "+err.Error()
	}
	s.checkHealthSoon()
	s.setFlash(w, r, kind, msg)
}

// appTurnedOn brings the tunnel routes of an environment that is on again
// back and logs why it is.
func (s *Server) appTurnedOn(ctx context.Context, projectID int64, env string, nodeID int64, why string) error {
	err := s.applyTunnel(ctx, nodeID)
	if err != nil {
		why += fmt.Sprintf(", but restoring the %s tunnel routes failed: %s", env, err)
	}
	_ = s.store.AddProjectEvent(ctx, projectID, "info", "deploy.on", why)
	return err
}
