package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"copperforge/internal/store"
)

// ---- Automatic sync with the remote (issue #141) --------------------------
//
// A project with automatic sync on (store.Project.AutoSync, which needs a
// remote and Allow pushing) pushes its dev branch after every change
// (afterMerge -> autoPushAfterMerge; prod is already pushed on Promote). Its
// push webhook, POST /hooks/projects/{id}/push signed with the project's
// sync secret, pulls commits pushed elsewhere into dev or prod and deploys
// them with trigger "pull", which skips the security review by the
// administrator's decision. The webhook body only names the branch: what is
// deployed is always fetched from the project's own remote.
//
// Loops: Copperforge's own pushes come back as webhooks. The pull finds
// nothing new, so nothing runs; workflow webhooks skip a push whose head
// Copperforge pushed itself (ownPushes), so a workflow that merges does not
// restart itself.

// ownPushes remembers the commits automatic sync pushed, per project, for
// a while, so their webhook echoes are recognised.
type ownPushes struct {
	mu   sync.Mutex
	seen map[int64]map[string]time.Time
}

const ownPushTTL = 30 * time.Minute

func (o *ownPushes) add(projectID int64, commit string) {
	if commit == "" {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen == nil {
		o.seen = map[int64]map[string]time.Time{}
	}
	m := o.seen[projectID]
	if m == nil {
		m = map[string]time.Time{}
		o.seen[projectID] = m
	}
	now := time.Now()
	for c, at := range m {
		if now.Sub(at) > ownPushTTL {
			delete(m, c)
		}
	}
	m[commit] = now
}

func (o *ownPushes) has(projectID int64, commit string) bool {
	if commit == "" {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	at, ok := o.seen[projectID][commit]
	return ok && time.Since(at) <= ownPushTTL
}

// autoSyncOn reports whether a project syncs with its remote automatically.
// Turning it on requires a remote and pushing allowed; both are checked
// again here, since they can be changed later.
func autoSyncOn(p store.Project) bool {
	return p.AutoSync && p.GitPush && p.RepoURL != ""
}

// pushHead is the head commit a webhook body reports ("after" in GitHub,
// Gitea and Forgejo push events).
func pushHead(body []byte) string {
	var p struct {
		After string `json:"after"`
	}
	if json.Unmarshal(body, &p) != nil {
		return ""
	}
	return p.After
}

// autoPushAfterMerge pushes the dev branch in the background after it
// changed, when the project syncs automatically. It first pulls the remote
// (a conflict or unrelated history stops it, never a reset or force), and
// when that brought commits in it runs what a pulled change starts.
func (s *Server) autoPushAfterMerge(ctx context.Context, projectID int64) string {
	p, err := s.store.GetProject(context.WithoutCancel(ctx), projectID)
	if err != nil || !autoSyncOn(p) {
		return ""
	}
	if s.store.ReconcileLocked(ctx, projectID) {
		return "" // one part was accepted (issue #178): syncHeld pushes it
	}
	// The merge's actor decides whether its dev deployment is reviewed
	// (devAfterMerge); keep it for the redeploy after a pull.
	bg := s.chatCtx
	if actor, ok := store.ActorFrom(ctx); ok {
		bg = store.WithActor(bg, actor)
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		pulled, err := s.repos.Pull(bg, projectID, p.DefaultBranch)
		if err != nil {
			return // logged by Pull; nothing is pushed over a conflict
		}
		if pulled.Pushed {
			s.ownPushes.add(projectID, pulled.After)
		}
		if tip, err := s.repos.Manager().DefaultTip(projectID, p.DefaultBranch); err == nil {
			s.ownPushes.add(projectID, tip) // before the push, so a fast echo is recognised
		}
		_, _ = s.repos.AutoPushDefault(bg, projectID)
		if pulled.Changed {
			// The new tip holds this merge too, so it is deployed the way
			// the merge was (reviewed when no person made it), not as a
			// pull: only commits pushed elsewhere skip the review.
			what := "commits pulled from the remote (" + shortSHA(pulled.After) + ")"
			s.refreshContextAfterMerge(bg, projectID, what)
			s.docsAfterMerge(bg, projectID, what, "")
			s.envAfterMerge(bg, projectID)
			s.devAfterMerge(bg, projectID)
		}
	}()
	return "Pushing it to the remote (automatic sync)."
}

// afterDevPull runs what a change of the dev branch starts (context refresh,
// docs run, dev deployment), for commits pulled from the remote. Unlike
// afterMerge it does not push (the branch now matches the remote, or Pull
// pushed its merge commit) and its dev deployment is not reviewed.
func (s *Server) afterDevPull(ctx context.Context, projectID int64, commit string) {
	what := "commits pulled from the remote (" + shortSHA(commit) + ")"
	s.refreshContextAfterMerge(ctx, projectID, what)
	s.docsAfterMerge(ctx, projectID, what, "")
	s.envAfterMerge(ctx, projectID)
	if _, err := s.devDeployAs(ctx, projectID, store.TriggerPull); err != nil &&
		!errors.Is(err, store.ErrConflict) && !errors.Is(err, errDeployNodeUnset) {
		_ = s.store.AddProjectEvent(ctx, projectID, "warn", "deploy.dev_failed", "The dev deployment of the pulled commits could not start: "+err.Error())
	}
}

// pullProd brings commits pushed to the remote's prod branch in and
// deploys them to production (trigger "pull", not reviewed). When another
// deployment runs, the prod deployment waits for it (prod_wanted).
func (s *Server) pullProd(ctx context.Context, p store.Project, cfg store.DeployConfig) {
	pulled, err := s.repos.Pull(ctx, p.ID, cfg.ProdBranch)
	if err != nil || !pulled.Changed {
		return
	}
	if pulled.Pushed {
		s.ownPushes.add(p.ID, pulled.After)
	}
	if !s.deploymentsOn(ctx, cfg) || cfg.ProdNodeID == 0 {
		return
	}
	_, err = s.startDeployment(ctx, p, cfg, pulled.After, store.TriggerPull, store.EnvProd)
	switch {
	case errors.Is(err, store.ErrConflict):
		_ = s.store.SetProdWanted(ctx, p.ID, true)
		_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.prod_waiting", "A prod deployment of the pulled commits waits for the running deployment to end")
	case err != nil:
		_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "deploy.prod_failed", "The prod deployment of the pulled commits could not start: "+err.Error())
	}
}

// startWantedProdDeploy starts a prod deployment of pulled commits that
// waited for a deployment to end; it deploys the prod branch's tip then.
func (s *Server) startWantedProdDeploy(ctx context.Context, projectID int64) {
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil || !cfg.ProdWanted {
		return
	}
	_ = s.store.SetProdWanted(ctx, projectID, false)
	p, err := s.store.GetProject(ctx, projectID)
	if err != nil || !s.deploymentsOn(ctx, cfg) || cfg.ProdNodeID == 0 {
		return
	}
	st, err := s.repos.ProdStatusWait(ctx, projectID, cfg.ProdBranch) // background: wait, never drop it as busy
	if err != nil || st.ProdTip == "" {
		return
	}
	if _, err := s.startDeployment(ctx, p, cfg, st.ProdTip, store.TriggerPull, store.EnvProd); err != nil && !errors.Is(err, store.ErrConflict) {
		_ = s.store.AddProjectEvent(ctx, projectID, "warn", "deploy.prod_failed", "The waiting prod deployment could not start: "+err.Error())
	} else if errors.Is(err, store.ErrConflict) {
		_ = s.store.SetProdWanted(ctx, projectID, true)
	}
}

// syncBranch pulls commits pushed elsewhere into the dev or prod branch and
// starts what they start.
func (s *Server) syncBranch(ctx context.Context, p store.Project, cfg store.DeployConfig, branch string) {
	if branch == cfg.ProdBranch {
		s.pullProd(ctx, p, cfg)
		return
	}
	pulled, err := s.repos.Pull(ctx, p.ID, branch)
	if err != nil || !pulled.Changed {
		return
	}
	if pulled.Pushed {
		s.ownPushes.add(p.ID, pulled.After)
	}
	s.afterDevPull(ctx, p.ID, pulled.After)
}

// syncHeld syncs both branches in the background once a reconcile ended
// (issue #178): pushes that arrived meanwhile were held, and so was pushing
// what was accepted (changed).
func (s *Server) syncHeld(ctx context.Context, p store.Project, cfg store.DeployConfig, changed bool) {
	if !autoSyncOn(p) {
		return
	}
	if changed {
		s.autoPushAfterMerge(ctx, p.ID) // pulls first
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		if !changed {
			s.syncBranch(s.chatCtx, p, cfg, p.DefaultBranch)
		}
		if s.repos.Manager().HasBranch(p.ID, cfg.ProdBranch) { // promoted before
			s.syncBranch(s.chatCtx, p, cfg, cfg.ProdBranch)
		}
	}()
}

// handleProjectPushHook is the project's push webhook (issue #141). It
// answers at once and pulls in the background. The body is only used to
// tell which branch moved.
func (s *Server) handleProjectPushHook(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusNotFound, webhookResponse{Status: "error", Error: "not found"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil || len(body) > maxWebhookBody {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Error: "could not read body (1 MiB max)"})
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, webhookResponse{Status: "error", Error: "not found"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Error: "internal error"})
		return
	}
	token, err := s.store.ProjectSyncToken(r.Context(), id)
	// An empty secret never verifies (verifyWebhook would accept an empty bearer token).
	if err != nil || token == "" || !verifyWebhook(r, body, token) {
		s.log.Warn("push hook: invalid credentials", "project", id, "ip", clientIP(r))
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Error: "invalid token or signature"})
		return
	}
	if !autoSyncOn(p) {
		writeJSON(w, http.StatusForbidden, webhookResponse{Status: "error", Error: "automatic sync is off for this project"})
		return
	}
	event := firstHeader(r, "X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event")
	if event == "ping" {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "pong"})
		return
	}
	if event != "" && event != "push" {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Error: "only push events sync"})
		return
	}
	var push struct {
		Ref string `json:"ref"`
	}
	_ = json.Unmarshal(body, &push)
	cfg, err := s.store.GetDeployConfig(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Error: "internal error"})
		return
	}
	var branch string
	switch push.Ref {
	case "refs/heads/" + p.DefaultBranch:
		branch = p.DefaultBranch
	case "refs/heads/" + cfg.ProdBranch:
		branch = cfg.ProdBranch
	default:
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Error: "not a push to the dev or prod branch"})
		return
	}
	if s.store.ReconcileLocked(r.Context(), id) {
		// Issue #178: nothing moves the branches under a reconcile; the
		// pull happens when it ends (syncHeld).
		_ = s.store.AddProjectEvent(r.Context(), id, "info", "git.sync_held", "A push to "+branch+" waits for the reconcile to finish")
		writeJSON(w, http.StatusAccepted, webhookResponse{Status: "held"})
		return
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.syncBranch(s.chatCtx, p, cfg, branch)
	}()
	writeJSON(w, http.StatusAccepted, webhookResponse{Status: "syncing"})
}

// ---- Git configuration tab: the Automatic sync card ------------------------

type syncPanel struct {
	Project     store.Project
	URL         string // the push webhook's address
	Token       string // its secret (shown to administrators only)
	CanEnable   bool   // a remote and pushing allowed
	ForgejoRepo string // "owner/repo" on the global Forgejo, for Register
	Message     string
	Warning     string
}

func (s *Server) syncPanel(r *http.Request, p store.Project) syncPanel {
	sp := syncPanel{Project: p, URL: fmt.Sprintf("%s/hooks/projects/%d/push", s.baseURL(r), p.ID),
		CanEnable: p.GitPush && p.RepoURL != ""}
	if p.AutoSync {
		sp.Token, _ = s.store.ProjectSyncToken(r.Context(), p.ID)
		if _, owner, repo, ok := s.projectForgejoRepo(r.Context(), p); ok {
			sp.ForgejoRepo = owner + "/" + repo
		}
	}
	return sp
}

// renderSyncPanel answers a sync card button: the card for htmx, else a
// flash and the Git tab.
func (s *Server) renderSyncPanel(w http.ResponseWriter, r *http.Request, id int64, msg, warning string) {
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if !wantsFragment(r) {
		if warning != "" {
			s.setFlash(w, r, "error", warning)
		} else if msg != "" {
			s.setFlash(w, r, "ok", msg)
		}
		s.redirect(w, r, "/projects/"+itoa64(id)+"/git")
		return
	}
	sp := s.syncPanel(r, p)
	sp.Message, sp.Warning = msg, warning
	s.fragment(w, r, http.StatusOK, "project", "sync-panel", sp)
}

func (s *Server) handleSyncToggle(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	on := !p.AutoSync
	if on && (p.RepoURL == "" || !p.GitPush) {
		s.renderSyncPanel(w, r, p.ID, "", "Automatic sync needs a remote repository and Allow pushing (Edit project).")
		return
	}
	if err := s.store.SetProjectAutoSync(r.Context(), p.ID, on); err != nil {
		s.storeError(w, r, err)
		return
	}
	msg := "Automatic sync turned off."
	if on {
		msg = "Automatic sync turned on. Add the push webhook to the remote repository so pushes made elsewhere are pulled and deployed."
	}
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "git.auto_sync", msg)
	s.renderSyncPanel(w, r, p.ID, msg, "")
}

func (s *Server) handleSyncRotate(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if _, err := s.store.RotateProjectSyncToken(r.Context(), p.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "git.sync_secret", "Push webhook secret replaced")
	s.renderSyncPanel(w, r, p.ID, "New secret made; update it in the remote's webhook (or register again).", "")
}

// handleSyncForgejo registers the push webhook on the global Forgejo
// instance, like a workflow's Register webhook (issue #27).
func (s *Server) handleSyncForgejo(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	if !autoSyncOn(p) {
		s.renderSyncPanel(w, r, p.ID, "", "Turn automatic sync on first.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), forgejoTimeout)
	defer cancel()
	c, owner, repo, ok := s.projectForgejoRepo(ctx, p)
	if !ok {
		s.renderSyncPanel(w, r, p.ID, "", "The project's repository is not on the configured Forgejo instance.")
		return
	}
	target := fmt.Sprintf("%s/hooks/projects/%d/push", s.baseURL(r), p.ID)
	if u, err := url.Parse(target); err != nil || u.Host == "" {
		s.renderSyncPanel(w, r, p.ID, "", "Set AGENTFLOW_BASE_URL so Forgejo knows where to send events.")
		return
	}
	token, err := s.store.ProjectSyncToken(r.Context(), p.ID)
	if err != nil || token == "" {
		s.renderSyncPanel(w, r, p.ID, "", "The project has no push webhook secret; turn automatic sync off and on again.")
		return
	}
	hooks, err := c.Hooks(ctx, owner, repo)
	if err != nil {
		s.renderSyncPanel(w, r, p.ID, "", "Could not list the repository's webhooks: "+err.Error())
		return
	}
	verb, existing := "Registered", int64(0)
	for _, h := range hooks {
		if h.Config["url"] == target {
			existing = h.ID
		}
	}
	if existing != 0 {
		verb = "Updated"
		_, err = c.EditHook(ctx, owner, repo, existing, target, token, []string{"push"})
	} else {
		_, err = c.CreateHook(ctx, owner, repo, target, token, []string{"push"})
	}
	if err != nil {
		s.renderSyncPanel(w, r, p.ID, "", "Could not register the webhook on "+owner+"/"+repo+": "+err.Error())
		return
	}
	msg := fmt.Sprintf("%s the push webhook on %s/%s.", verb, owner, repo)
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "webhook.forgejo", msg+" (automatic sync)")
	if s.cfg.BaseURL == "" {
		msg += " AGENTFLOW_BASE_URL is not set, so the address was taken from this request; check it is reachable from Forgejo."
	}
	s.renderSyncPanel(w, r, p.ID, strings.TrimSpace(msg), "")
}
