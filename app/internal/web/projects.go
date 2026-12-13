package web

import (
	"context"
	"copperforge/internal/analyze"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/forge"
	"copperforge/internal/forgejo"
	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// projectFormExtra carries non-field state into the project form.
type projectFormExtra struct {
	ID       int64
	TokenSet bool
	Tech     techPrefsView // issue #184
}

func projectValues(p store.Project) url.Values {
	return url.Values{
		"name": {p.Name}, "repo_url": {p.RepoURL}, "default_branch": {p.DefaultBranch},
		"description": {p.Description}, "context": {p.Context},
		"git_push": {checkbox(p.GitPush)}, "git_username": {p.GitUsername},
		"agent_downloads": {checkbox(p.AgentDownloads)},
		"made_in_off":     {checkbox(p.NoMadeIn)},
	}
}

func checkbox(b bool) string {
	if b {
		return "on"
	}
	return ""
}

func (s *Server) handleProjectNew(w http.ResponseWriter, r *http.Request) {
	tech, err := s.store.TechPrefs(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f := formData{Values: url.Values{"default_branch": {"main"}, "git_push": {"on"}}, Errors: formErrors{},
		Extra: projectFormExtra{Tech: newTechPrefsView(nil, tech, nil, true)}}
	s.page(w, r, http.StatusOK, "project_form", "projects", "New project", f)
}

func (s *Server) handleProjectEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	tech, err := s.store.TechPrefs(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	own, err := s.store.ProjectTechPrefs(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	f := formData{Values: projectValues(p), Errors: formErrors{},
		Extra: projectFormExtra{ID: p.ID, TokenSet: p.GitTokenSet, Tech: newTechPrefsView(own, tech, nil, true)}}
	s.page(w, r, http.StatusOK, "project_form", "projects", "Edit "+p.Name, f)
}

// parseProject reads the project fields and the write-only access token.
func parseProject(f formData) (store.Project, string) {
	p := store.Project{
		Name:          f.text("name", "Name", true, 100),
		RepoURL:       f.text("repo_url", "Repository URL", false, 500),
		DefaultBranch: f.text("default_branch", "Default branch", true, 100),
		Description:   f.text("description", "Description", false, 2000),
		Context:       f.text("context", "Context", false, analyze.MaxContext), // issue #54
		GitPush:       f.checked("git_push"),
		GitUsername:   f.text("git_username", "Username", false, 200),
	}
	p.AgentDownloads = f.checked("agent_downloads") // issue #154
	switch {
	case !validRepoURL(p.RepoURL):
		f.Errors["repo_url"] = "Enter an http(s), ssh or git@host:path repository URL."
	case urlHasPassword(p.RepoURL):
		f.Errors["repo_url"] = "Do not put credentials in the URL; use the access token field instead."
	}
	if !validBranchName(p.DefaultBranch) {
		f.Errors["default_branch"] = "Enter a valid git branch name."
	}
	// The token is write-only: it is never rendered back into the form.
	token := f.text("git_token", "Access token", false, 2000)
	f.Values.Del("git_token")
	// With an SSH remote the token is only used for forge API reads of
	// issues and pull requests (issue #24); git itself uses the deploy key.
	if token != "" && p.RepoURL == "" {
		f.Errors["git_token"] = "An access token needs a repository URL."
	}
	return p, token
}

func urlHasPassword(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return false
	}
	_, ok := u.User.Password()
	return ok
}

// validBranchName applies the main rules of git check-ref-format.
func validBranchName(b string) bool {
	if b == "" || strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") ||
		strings.HasSuffix(b, ".") || strings.HasSuffix(b, ".lock") || strings.Contains(b, "..") ||
		strings.Contains(b, "//") || strings.Contains(b, "@{") || b == "@" {
		return false
	}
	for _, r := range b {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

// handleProjectSave creates (no id) or updates (id) a project.
func (s *Server) handleProjectSave(w http.ResponseWriter, r *http.Request) {
	f := newForm(r)
	p, token := parseProject(f)
	clearToken := f.checked("git_token_clear")
	var id int64
	extra, hadDownloads, hadMadeIn := projectFormExtra{}, false, true // a new project has the footer on (issue #189)
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = pathID(r, "id"); !ok {
			s.notFound(w, r)
			return
		}
		old, err := s.store.GetProject(r.Context(), id)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		extra = projectFormExtra{ID: id, TokenSet: old.GitTokenSet}
		hadDownloads = old.AgentDownloads
		hadMadeIn = !old.NoMadeIn
		p.ID = id
	}
	prefs, hasPrefs := techPrefsFromForm(f) // issue #184
	tech, err := s.store.TechPrefs(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	extra.Tech = newTechPrefsView(prefs, tech, f.Errors, true)
	f.Extra = extra
	title := "New project"
	if id > 0 {
		title = "Edit project"
	}
	if f.Errors.any() {
		s.page(w, r, http.StatusUnprocessableEntity, "project_form", "projects", title, f)
		return
	}

	if id > 0 {
		err = s.store.UpdateProject(r.Context(), p)
	} else {
		id, err = s.store.CreateProject(r.Context(), p)
	}
	if errors.Is(err, store.ErrConflict) {
		f.Errors["name"] = "A project with this name already exists."
		s.page(w, r, http.StatusUnprocessableEntity, "project_form", "projects", title, f)
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.saveProjectCredentials(r.Context(), id, p, token, clearToken); err != nil {
		s.serverError(w, r, err)
		return
	}
	if extra.ID == 0 { // a new project
		s.seedProjectWorkflows(r.Context(), id)
	}
	_ = s.store.AddProjectEvent(r.Context(), id, "info", "project.saved", "Project \""+p.Name+"\" saved")
	if hasPrefs {
		if err := s.store.SetProjectTechPrefs(r.Context(), id, prefs); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	// Issue #189: an explicit opt-out, so a post without the box (import,
	// chat, scripts) keeps the default: the footer on.
	madeIn := !f.checked("made_in_off")
	if madeIn != hadMadeIn {
		if err := s.store.SetProjectMadeIn(r.Context(), id, madeIn); err != nil {
			s.serverError(w, r, err)
			return
		}
		state := map[bool]string{true: "on", false: "off"}[madeIn]
		_ = s.store.AddProjectEvent(r.Context(), id, "info", "project.made_in", "\"Made in Copperforge\" footer turned "+state+" for \""+p.Name+"\"")
	}
	if p.AgentDownloads != hadDownloads {
		state := map[bool]string{true: "on", false: "off"}[p.AgentDownloads]
		_ = s.store.AddProjectEvent(r.Context(), id, "info", "project.downloads", "Agent downloads from the internet turned "+state+" for \""+p.Name+"\"")
	}
	s.setFlash(w, r, "ok", "Project saved.")
	s.redirect(w, r, "/projects/"+strconv.FormatInt(id, 10))
}

func (s *Server) handleProjectDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	tunnelNodes := s.tunnelsForgetProject(r.Context(), id) // issue #142
	if err := s.store.DeleteProject(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	for _, n := range tunnelNodes {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(s.chatCtx), 2*time.Minute)
			defer cancel()
			_ = s.applyTunnel(ctx, n)
			s.tunnelFirewall(n)
		}()
	}
	// The ID may be reused by a later project, so its repository must go too.
	if err := s.repos.Manager().Remove(id); err != nil {
		s.log.Error("remove project repository", "project", id, "err", err)
	}
	_ = s.store.AddEvent(r.Context(), 0, "warn", "project.deleted", "Project \""+p.Name+"\" deleted")
	s.setFlash(w, r, "ok", "Project deleted.")
	s.redirect(w, r, "/projects")
}

// saveProjectCredentials stores a new or removed token and makes sure an SSH
// remote has a deploy key.
func (s *Server) saveProjectCredentials(ctx context.Context, id int64, p store.Project, token string, clear bool) error {
	switch {
	case token != "":
		if err := s.store.SetProjectToken(ctx, id, token); err != nil {
			return err
		}
	case clear:
		if err := s.store.SetProjectToken(ctx, id, ""); err != nil {
			return err
		}
	}
	if !gitrepo.IsSSH(p.RepoURL) {
		return nil
	}
	cur, err := s.store.GetProject(ctx, id)
	if err != nil || cur.SSHPublicKey != "" {
		return err
	}
	return s.newDeployKey(ctx, id)
}

func (s *Server) newDeployKey(ctx context.Context, id int64) error {
	priv, pub, err := gitrepo.GenerateDeployKey(fmt.Sprintf("agentflow-project-%d", id))
	if err != nil {
		return err
	}
	return s.store.SetProjectDeployKey(ctx, id, priv, pub)
}

// ---- Repository panel on the project page --------------------------------

type repoPanel struct {
	Project     store.Project
	Status      gitrepo.Status
	SSH         bool
	HTTP        bool
	HostKeyHost string
	HostKeyFP   string
	// Forge names the API that issue and pull request tools use (issue
	// #24), e.g. "Gitea/Forgejo API (owner/repo)"; "" when unsupported.
	Forge   string
	Message string
	Warning string
	// GlobalToken: the project has no token of its own and uses the
	// global Forgejo token (issue #27).
	GlobalToken bool
	// LatestRun is the newest succeeded run saved to a branch, offered as a
	// download (issue #33); nil when there is none.
	LatestRun *store.Run
}

func (s *Server) repoPanel(p store.Project, msg, warning string) repoPanel {
	st, err := s.repos.Manager().Status(gitrepo.ProjectRepo(p, store.ProjectSecrets{}))
	if err != nil {
		s.log.Warn("repository status", "project", p.ID, "err", err)
	}
	host, fp := gitrepo.HostKeyFingerprint(p.SSHHostKey)
	rp := repoPanel{Project: p, Status: st, SSH: gitrepo.IsSSH(p.RepoURL), HTTP: gitrepo.IsHTTP(p.RepoURL),
		HostKeyHost: host, HostKeyFP: fp, Message: msg, Warning: warning}
	if run, err := s.latestSavedRun(context.Background(), p.ID); err != nil {
		s.log.Warn("latest saved run", "project", p.ID, "err", err)
	} else {
		rp.LatestRun = run
	}
	if p.RepoURL != "" {
		if fc, err := forge.New(p.RepoURL, ""); err == nil {
			kind := "Gitea/Forgejo API"
			if fc.Kind == forge.GitHub {
				kind = "GitHub API"
			}
			rp.Forge = fmt.Sprintf("%s (%s)", kind, fc.Name())
		}
		if !p.GitTokenSet {
			if f, err := s.store.Forgejo(context.Background()); err == nil && f.Enabled() && forgejo.TokenFor(f.URL, p.RepoURL) {
				rp.GlobalToken = true
			}
		}
	}
	return rp
}

// repoAction runs act for the project and re-renders the repository panel.
func (s *Server) repoAction(w http.ResponseWriter, r *http.Request, act func(p store.Project) (msg, warning string, err error)) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	msg, warning, err := act(p)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if p, err = s.store.GetProject(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	if !wantsFragment(r) {
		if warning != "" {
			s.setFlash(w, r, "error", warning)
		} else {
			s.setFlash(w, r, "ok", msg)
		}
		s.redirect(w, r, "/projects/"+strconv.FormatInt(id, 10)+"/git")
		return
	}
	s.fragment(w, r, http.StatusOK, "project", "repo-panel", s.repoPanel(p, msg, warning))
}

// handleRepoCheck fetches from the remote (or prepares the local repository)
// so problems with the URL or credentials show up before a run finishes.
func (s *Server) handleRepoCheck(w http.ResponseWriter, r *http.Request) {
	s.repoAction(w, r, func(p store.Project) (string, string, error) {
		_, proj, err := s.repos.LoadProject(r.Context(), p.ID)
		if err != nil {
			return "", "", err
		}
		ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		defer cancel()
		st, warning, hostKey, err := s.repos.Manager().Check(ctx, proj)
		s.repos.PinHostKey(context.WithoutCancel(ctx), p.ID, hostKey)
		if err != nil {
			return "", "Repository error: " + err.Error(), nil
		}
		if warning != "" {
			return "", warning, nil
		}
		switch {
		case p.RepoURL == "":
			return "Local repository is ready.", "", nil
		case st.BaseCommit != "":
			return fmt.Sprintf("Fetched. New runs start from %s at %s.", st.BaseRef, shortSHA(st.BaseCommit)), "", nil
		default:
			return "Connected; the remote is empty, so the first run branch will start it.", "", nil
		}
	})
}

func (s *Server) handleRepoForgetHostKey(w http.ResponseWriter, r *http.Request) {
	s.repoAction(w, r, func(p store.Project) (string, string, error) {
		if err := s.store.SetProjectHostKey(r.Context(), p.ID, ""); err != nil {
			return "", "", err
		}
		_ = s.store.AddProjectEvent(r.Context(), p.ID, "warn", "git.host_key_cleared", "Cleared the pinned SSH host key for project \""+p.Name+"\"")
		return "Pinned host key cleared; the next connection pins the server's current key.", "", nil
	})
}

func (s *Server) handleRepoNewDeployKey(w http.ResponseWriter, r *http.Request) {
	s.repoAction(w, r, func(p store.Project) (string, string, error) {
		if !gitrepo.IsSSH(p.RepoURL) {
			return "", "Deploy keys are only used with SSH remotes.", nil
		}
		if err := s.newDeployKey(r.Context(), p.ID); err != nil {
			return "", "", err
		}
		_ = s.store.AddProjectEvent(r.Context(), p.ID, "warn", "git.deploy_key_rotated", "Generated a new deploy key for project \""+p.Name+"\"")
		return "New deploy key generated. Replace the old key on your git server.", "", nil
	})
}

func shortSHA(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}
