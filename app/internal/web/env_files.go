package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/deploy"
	"copperforge/internal/dotenv"
	"copperforge/internal/store"
)

// The .env tab (issue #183): the dev and prod .env of a project, saved in
// Copperforge and placed on the node by each deployment, or by "Apply now"
// without one. The page lists names only; showing the values asks for the
// administrator's password like a node shell and is logged. Values never
// go into events, flash messages, prompts or the MCP server.

// envTab is the .env tab.
type envTab struct {
	Panels   []envPanel
	NoReader bool // containers are set up, but no service reads the .env

	// The form made from .env.example (issue #185, env_example.go).
	Example       envExample
	Undocumented  []string // suggested variables the example files miss
	Autofill      *autofillState
	AutofillModel string
	CanAutofill   bool
}

// envVar is a listed variable.
type envVar struct {
	Name     string
	Empty    bool
	Database bool // the managed database's own value wins
}

// envPanel is one environment's card.
type envPanel struct {
	Env       string
	Node      string // "" = none set
	Managed   bool   // saved in Copperforge
	File      store.EnvFile
	Vars      []envVar
	Applied   bool
	CanApply  bool
	Applying  bool
	ApplyErr  string // the last attempt's failure
	NeedsPass bool
	Missing   []envField // documented variables to fill in
	Saved     []envField // and the ones that have a value
	// Set when a form comes back or the values are shown.
	Reveal       bool
	Text         string
	Version      int64
	Error        string
	Name         string
	Value        string
	OfferReplace bool // the node has its own file: offer to replace it
}

// envApplies tracks the changes being applied, by project and environment.
type envApplies struct {
	mu sync.Mutex
	m  map[string]envApply
}

type envApply struct {
	running bool
	version int64
	err     string
}

func (a *envApplies) get(key string) envApply {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.m[key]
}

func (a *envApplies) set(key string, v envApply) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.m == nil {
		a.m = map[string]envApply{}
	}
	a.m[key] = v
}

// errEnvStale refuses a text edit of a file that changed meanwhile.
var errEnvStale = errors.New("the file changed since you opened it: show the values again and redo your edit")

func envURL(id int64, env string) string { return "/projects/" + itoa64(id) + "/env#env-" + env }

func (s *Server) handleProjectEnv(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "env")
	if !ok {
		return
	}
	s.renderEnvTab(w, r, d, http.StatusOK, "", nil)
}

// renderEnvTab renders the tab; change edits the panel of env.
func (s *Server) renderEnvTab(w http.ResponseWriter, r *http.Request, d projectDetail, status int, env string, change func(*envPanel)) {
	ctx := r.Context()
	cfg, err := s.store.GetDeployConfig(ctx, d.Project.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if t := s.deployer.Template(ctx, d.Project.ID, cfg); t != nil {
		d.Env.NoReader = true
		for _, sv := range t.Services {
			if sv.EnvFile || sv.Database {
				d.Env.NoReader = false
			}
		}
	}
	s.loadEnvExample(ctx, d.Project, cfg, &d.Env)
	for _, e := range []string{store.EnvProd, store.EnvDev} {
		p, err := s.envPanel(r, d.Project, cfg, e)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		fillEnvForm(&p, d.Env.Example)
		if e == env && change != nil {
			change(&p)
		}
		d.Env.Panels = append(d.Env.Panels, p)
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderProjectTabStatus(w, r, d, status)
}

func (s *Server) envPanel(r *http.Request, p store.Project, cfg store.DeployConfig, env string) (envPanel, error) {
	ctx := r.Context()
	v := envPanel{Env: env, NeedsPass: s.needsPassword(sessionFrom(ctx))}
	nodeID := cfg.NodeFor(env)
	connected := false
	if nodeID != 0 {
		n, c, err := s.deployer.Nodes.Node(ctx, nodeID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return v, err
		}
		v.Node, connected = n.Name, c
	}
	f, err := s.store.GetEnvFile(ctx, p.ID, env)
	if errors.Is(err, store.ErrNotFound) {
		return v, nil
	}
	if err != nil {
		return v, err
	}
	v.Managed, v.File, v.Version = true, f, f.Version
	entries, err := dotenv.Parse(f.Content)
	if err != nil {
		return v, err
	}
	last := map[string]dotenv.Entry{}
	for _, e := range entries {
		last[e.Name] = e
	}
	for _, name := range dotenv.Names(entries) {
		v.Vars = append(v.Vars, envVar{Name: name, Empty: last[name].Empty(),
			Database: cfg.DatabaseOn() && slices.Contains(deploy.DBEnvNames, name)})
	}
	v.Applied = f.AppliedOn(nodeID)
	job := s.envApplies.get(dumpKey(p.ID, env))
	v.Applying = job.running
	if job.version == f.Version { // may be applied, with a failing health check
		v.ApplyErr = job.err
	}
	if !v.Applied && connected && s.deploymentsOn(ctx, cfg) && !s.store.ImportLocked(ctx, p.ID) && !cfg.Stopped(env) {
		if dep, err := s.store.LastDeployed(ctx, p.ID, env); err == nil && dep.NodeID == nodeID {
			v.CanApply = true
		}
	}
	return v, nil
}

// loadEnv loads the project and environment of a .env route.
func (s *Server) loadEnv(w http.ResponseWriter, r *http.Request) (projectDetail, string, bool) {
	env := r.PathValue("env")
	if env != store.EnvProd && env != store.EnvDev {
		s.notFound(w, r)
		return projectDetail{}, "", false
	}
	d, ok := s.loadProjectTab(w, r, "env")
	return d, env, ok
}

// unseenNodeFile explains why a first save must wait: the node has a .env
// Copperforge would overwrite ("" = go on).
func (s *Server) unseenNodeFile(ctx context.Context, projectID int64, env string) string {
	if _, err := s.store.GetEnvFile(ctx, projectID, env); err == nil {
		return ""
	}
	rctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := s.deployer.ReadEnv(rctx, projectID, env)
	if errors.Is(err, deploy.ErrNoEnvFile) {
		return ""
	}
	if err == nil {
		return "The " + env + " node already has a .env for this app, which saving here would replace. Import it first, or tick the box below to replace it."
	}
	if _, derr := s.store.LastDeployed(ctx, projectID, env); derr != nil {
		return "" // nothing was ever deployed there
	}
	return "Could not check whether the " + env + " node has a .env of its own (" + deploy.Scrub(err.Error()) + "). Try again when the node is connected, or tick the box below to replace whatever it has."
}

// saveEnv runs an edit and logs it by variable names. It returns a message
// when the edit was refused.
func (s *Server) saveEnv(r *http.Request, p store.Project, env string, edit func(old store.EnvFile) (string, error)) (string, error) {
	ctx := r.Context()
	var before, after string
	var refused error
	err := s.store.UpdateEnvFile(ctx, p.ID, env, func(old store.EnvFile) (string, error) {
		out, err := edit(old)
		if err == nil {
			_, err = dotenv.Parse(out)
		}
		refused, before, after = err, old.Content, out
		return out, err
	})
	if refused != nil {
		return "Not saved: " + refused.Error() + ".", nil
	}
	if err != nil {
		return "", err
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "env.saved", "The "+env+" .env was saved: "+envChanges(before, after))
	return "", nil
}

// envChanges names the variables that differ between two files.
func envChanges(before, after string) string {
	values := func(text string) (map[string]string, []string) {
		entries, _ := dotenv.Parse(text)
		m := map[string]string{}
		for _, e := range entries {
			m[e.Name] = e.Value()
		}
		return m, dotenv.Names(entries)
	}
	old, oldNames := values(before)
	now, nowNames := values(after)
	var added, changed, removed []string
	for _, n := range nowNames {
		if v, ok := old[n]; !ok {
			added = append(added, n)
		} else if v != now[n] {
			changed = append(changed, n)
		}
	}
	for _, n := range oldNames {
		if _, ok := now[n]; !ok {
			removed = append(removed, n)
		}
	}
	var parts []string
	for _, g := range []struct {
		what  string
		names []string
	}{{"added", added}, {"changed", changed}, {"removed", removed}} {
		if len(g.names) > 0 {
			parts = append(parts, g.what+" "+strings.Join(g.names, ", "))
		}
	}
	if len(parts) == 0 {
		return "no variable changed"
	}
	return clipText(strings.Join(parts, "; "), 600)
}

// handleEnvSet adds a variable or replaces its value.
func (s *Server) handleEnvSet(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok {
		return
	}
	name, value := strings.TrimSpace(r.PostFormValue("name")), dotenv.Normalize(r.PostFormValue("value"))
	back := func(msg string, offer bool) {
		s.renderEnvTab(w, r, d, http.StatusUnprocessableEntity, env, func(p *envPanel) {
			p.Error, p.Name, p.Value, p.OfferReplace = msg, name, value, offer
		})
	}
	if r.PostFormValue("replace") != "yes" {
		if msg := s.unseenNodeFile(r.Context(), d.Project.ID, env); msg != "" {
			back(msg, true)
			return
		}
	}
	msg, err := s.saveEnv(r, d.Project, env, func(old store.EnvFile) (string, error) { return dotenv.Set(old.Content, name, value) })
	switch {
	case err != nil:
		s.storeError(w, r, err)
	case msg != "":
		back(msg, false)
	default:
		s.setFlash(w, r, "ok", "Saved "+name+" in the "+env+" .env.")
		s.redirect(w, r, envURL(d.Project.ID, env))
	}
}

// handleEnvDelete removes a variable.
func (s *Server) handleEnvDelete(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok {
		return
	}
	name := r.PostFormValue("name")
	msg, err := s.saveEnv(r, d.Project, env, func(old store.EnvFile) (string, error) {
		out, found, err := dotenv.Delete(old.Content, name)
		if err == nil && !found {
			err = errors.New("the file has no such variable")
		}
		return out, err
	})
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if msg != "" {
		s.setFlash(w, r, "error", msg)
	} else {
		s.setFlash(w, r, "ok", "Removed "+name+" from the "+env+" .env.")
	}
	s.redirect(w, r, envURL(d.Project.ID, env))
}

// handleEnvReveal shows an environment's whole file in an editor, after
// the administrator's password.
func (s *Server) handleEnvReveal(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok {
		return
	}
	sess := sessionFrom(r.Context())
	if s.needsPassword(sess) {
		status, msg := http.StatusForbidden, "Sign in again."
		if sess != nil {
			status, msg = s.checkPasswordAgain(r, sess, "showing a .env")
		}
		if msg != "" {
			s.renderEnvTab(w, r, d, status, env, func(p *envPanel) { p.Error = msg })
			return
		}
	}
	f, err := s.store.GetEnvFile(r.Context(), d.Project.ID, env)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	// No record, no values.
	if err := s.store.AddProjectEvent(r.Context(), d.Project.ID, "warn", "env.revealed", "The values of the "+env+" .env were shown"); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderEnvTab(w, r, d, http.StatusOK, env, func(p *envPanel) { p.Reveal, p.Text, p.Version = true, f.Content, f.Version })
}

// handleEnvText saves the whole file as edited.
func (s *Server) handleEnvText(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok {
		return
	}
	text := dotenv.Normalize(r.PostFormValue("content"))
	version, _ := strconv.ParseInt(r.PostFormValue("version"), 10, 64)
	msg, err := s.saveEnv(r, d.Project, env, func(old store.EnvFile) (string, error) {
		if old.Version == 0 || old.Version != version {
			return "", errEnvStale
		}
		return text, nil
	})
	switch {
	case err != nil:
		s.storeError(w, r, err)
	case msg != "":
		s.renderEnvTab(w, r, d, http.StatusUnprocessableEntity, env, func(p *envPanel) {
			p.Error, p.Reveal, p.Text, p.Version = msg, true, text, version
		})
	default:
		s.setFlash(w, r, "ok", "Saved the "+env+" .env.")
		s.redirect(w, r, envURL(d.Project.ID, env))
	}
}

// handleEnvImport saves the node's .env in Copperforge.
func (s *Server) handleEnvImport(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok || !s.confirmed(w, r, "Importing a .env") {
		return
	}
	ctx := r.Context()
	refuse := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, envURL(d.Project.ID, env))
	}
	text, err := s.deployer.ReadEnv(ctx, d.Project.ID, env)
	if err != nil {
		refuse("Nothing was imported: " + deploy.Scrub(err.Error()) + ".")
		return
	}
	first := false
	msg, err := s.saveEnv(r, d.Project, env, func(old store.EnvFile) (string, error) {
		first = old.Version == 0
		return dotenv.Normalize(text), nil
	})
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if msg != "" {
		refuse(msg + " Fix the file on the node (Shell tab), then import it again.")
		return
	}
	// The first import is the file the app was deployed with. A later one
	// was edited on the node, perhaps after the containers started.
	if cfg, err := s.store.GetDeployConfig(ctx, d.Project.ID); err == nil && first {
		_ = s.store.MarkEnvApplied(ctx, d.Project.ID, env, 1, cfg.NodeFor(env))
	}
	s.setFlash(w, r, "ok", "Imported the "+env+" .env from the node.")
	s.redirect(w, r, envURL(d.Project.ID, env))
}

// handleEnvApply recreates the running containers with the saved file
// (confirmed), in the background.
func (s *Server) handleEnvApply(w http.ResponseWriter, r *http.Request) {
	d, env, ok := s.loadEnv(w, r)
	if !ok || !s.confirmed(w, r, "Applying a .env") {
		return
	}
	ctx := r.Context()
	id := d.Project.ID
	refuse := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, envURL(id, env))
	}
	cfg, err := s.store.GetDeployConfig(ctx, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	v, err := s.envPanel(r, d.Project, cfg, env)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !v.CanApply {
		refuse("There is nothing to apply, or the " + env + " app cannot be reached now; its next deployment brings the saved file.")
		return
	}
	// Never during a deployment or a database backup of the project.
	if !s.dbLocks.tryLock(id) {
		refuse("A deployment, database backup or .env change of this project is running; try again when it ends.")
		return
	}
	key := dumpKey(id, env)
	s.envApplies.set(key, envApply{running: true, version: v.File.Version})
	ectx := context.WithoutCancel(ctx) // events keep the actor
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		defer s.dbLocks.unlock(id)
		actx, cancel := context.WithTimeout(s.chatCtx, 15*time.Minute)
		defer cancel()
		job := envApply{version: v.File.Version}
		if err := s.deployer.ApplyEnv(actx, id, env, testArchiveBase+testArchiveIDs.Add(1)); err != nil {
			job.err = err.Error()
			_ = s.store.AddProjectEvent(ectx, id, "warn", "env.apply_failed", fmt.Sprintf("Applying the %s .env on node %s: %s", env, v.Node, clipText(job.err, 600)))
		} else {
			_ = s.store.AddProjectEvent(ectx, id, "info", "env.applied", fmt.Sprintf("The %s app on node %s was restarted with the saved .env", env, v.Node))
		}
		s.envApplies.set(key, job)
	}()
	s.setFlash(w, r, "ok", "Restarting the "+env+" app with the saved .env.")
	s.redirect(w, r, envURL(id, env))
}
