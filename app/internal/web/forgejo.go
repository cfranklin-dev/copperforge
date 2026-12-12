package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/forgejo"
	"copperforge/internal/store"
)

// Optional global Forgejo integration (issue #27). With an instance URL and
// token saved on the Settings page:
//   - projects whose repository is on the instance and that have no access
//     token of their own use the instance token for git over HTTPS and for
//     issue and pull request reads (gitrepo.Recorder.LoadProject);
//   - /forgejo/repos lists the instance's repositories and creates a
//     project from one;
//   - a workflow's webhook can be registered on its project's repository;
//   - portal tickets can be mirrored as issues (Settings: mirror tickets).
//
// The token is write-only in the UI and only ever sent to the instance.

const forgejoTimeout = 15 * time.Second

// forgejoClient returns the instance client, or nil when the integration is
// not configured.
func (s *Server) forgejoClient(ctx context.Context) (*forgejo.Client, store.ForgejoSettings, error) {
	f, err := s.store.Forgejo(ctx)
	if err != nil || !f.Enabled() {
		return nil, f, err
	}
	c, err := forgejo.New(f.URL, f.Token)
	return c, f, err
}

// projectForgejoRepo returns the instance client and owner/repo of a project
// whose repository is on the instance.
func (s *Server) projectForgejoRepo(ctx context.Context, p store.Project) (c *forgejo.Client, owner, repo string, ok bool) {
	c, _, err := s.forgejoClient(ctx)
	if err != nil || c == nil {
		return nil, "", "", false
	}
	owner, repo, ok = c.RepoName(p.RepoURL)
	return c, owner, repo, ok
}

// ---- Settings -----------------------------------------------------------

type forgejoSettingsView struct {
	URL           string
	TokenSet      bool
	MirrorTickets bool
}

func (s *Server) forgejoSettingsView(ctx context.Context) (forgejoSettingsView, error) {
	f, err := s.store.Forgejo(ctx)
	return forgejoSettingsView{URL: f.URL, TokenSet: f.Token != "", MirrorTickets: f.MirrorTickets}, err
}

func (s *Server) handleForgejoSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	_ = r.ParseForm()
	fail := func(msg string) {
		d, err := s.settingsData(ctx)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.ForgejoError = msg
		s.page(w, r, http.StatusUnprocessableEntity, "settings", "settings", "Settings", d)
	}
	raw := strings.TrimSpace(r.PostFormValue("forgejo_url"))
	token := strings.TrimSpace(r.PostFormValue("forgejo_token"))
	clearAll := r.PostFormValue("forgejo_clear") == "on"
	if clearAll {
		for _, k := range []string{store.SettingForgejoURL, store.SettingForgejoToken, store.SettingForgejoMirror} {
			if err := s.store.DeleteSetting(ctx, k); err != nil {
				s.serverError(w, r, err)
				return
			}
		}
		_ = s.store.AddEvent(ctx, 0, "warn", "settings.forgejo", "Forgejo integration removed")
		s.setFlash(w, r, "ok", "Forgejo integration removed.")
		s.redirect(w, r, "/settings")
		return
	}
	base := ""
	if raw != "" {
		var err error
		if base, err = forgejo.ParseBase(raw); err != nil {
			fail(err.Error())
			return
		}
	}
	if token != "" && (len(token) > 500 || strings.ContainsAny(token, " \t\r\n")) {
		fail("That does not look like a Forgejo access token.")
		return
	}
	cur, err := s.store.Forgejo(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if base != "" && cur.Token != "" && token == "" && base != cur.URL {
		// The old token belongs to the old instance: never send it to a new host.
		fail("The instance address changed: enter the access token for the new instance too.")
		return
	}
	if base == "" && token != "" {
		fail("Enter the instance address for this token.")
		return
	}
	if err := s.store.SetSetting(ctx, store.SettingForgejoURL, base); err != nil {
		s.serverError(w, r, err)
		return
	}
	if token != "" {
		if err := s.store.SetSetting(ctx, store.SettingForgejoToken, token); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	mirror := "false"
	if r.PostFormValue("forgejo_mirror") == "on" {
		mirror = "true"
	}
	if err := s.store.SetSetting(ctx, store.SettingForgejoMirror, mirror); err != nil {
		s.serverError(w, r, err)
		return
	}
	msg := "Forgejo integration saved (" + base + ", ticket mirroring " + map[bool]string{true: "on", false: "off"}[mirror == "true"] + ")"
	if token != "" {
		msg += "; token updated"
	}
	_ = s.store.AddEvent(ctx, 0, "info", "settings.forgejo", msg)
	s.setFlash(w, r, "ok", "Forgejo settings saved.")
	s.redirect(w, r, "/settings")
}

func (s *Server) handleForgejoTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), forgejoTimeout)
	defer cancel()
	c, _, err := s.forgejoClient(ctx)
	switch {
	case err != nil:
		s.fragment(w, r, http.StatusOK, "settings", "forgejo-test", connTestData{Message: err.Error()})
		return
	case c == nil:
		s.fragment(w, r, http.StatusOK, "settings", "forgejo-test", connTestData{Message: "Save an instance address and token first."})
		return
	}
	u, err := c.Me(ctx)
	if err != nil {
		s.fragment(w, r, http.StatusOK, "settings", "forgejo-test", connTestData{Message: err.Error()})
		return
	}
	s.fragment(w, r, http.StatusOK, "settings", "forgejo-test", connTestData{OK: true, Message: "Connected to " + c.Base + " as " + u.Login + "."})
}

// ---- Repository import --------------------------------------------------

type forgejoReposData struct {
	Base  string
	Query string
	Page  int
	More  bool
	Repos []forgejo.Repo
	Have  map[string]int64 // clone URL -> existing project ID
	Error string
}

func (s *Server) handleForgejoRepos(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), forgejoTimeout)
	defer cancel()
	c, _, err := s.forgejoClient(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if c == nil {
		s.setFlash(w, r, "warn", "Set up the Forgejo integration on the Settings page first.")
		s.redirect(w, r, "/settings")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(q) > 100 {
		q = q[:100]
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 || page > 1000 {
		page = 1
	}
	d := forgejoReposData{Base: c.Base, Query: q, Page: page, Have: map[string]int64{}}
	d.Repos, d.More, err = c.SearchRepos(ctx, q, page)
	if err != nil {
		d.Error = err.Error()
	}
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, p := range projects {
		if o, n, ok := c.RepoName(p.RepoURL); ok {
			d.Have[strings.ToLower(o+"/"+n)] = p.ID
		}
	}
	s.page(w, r, http.StatusOK, "forgejo_repos", "projects", "Import from Forgejo", d)
}

func (s *Server) handleForgejoImport(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*forgejoTimeout)
	defer cancel()
	c, _, err := s.forgejoClient(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if c == nil {
		s.redirect(w, r, "/settings")
		return
	}
	owner, name, ok := strings.Cut(r.PostFormValue("repo"), "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		s.errorPage(w, r, http.StatusUnprocessableEntity, "Choose a repository from the list.")
		return
	}
	// Re-read the repository from the instance instead of trusting the form.
	repo, err := c.GetRepo(ctx, owner, name)
	if err != nil {
		s.setFlash(w, r, "error", "Could not read "+owner+"/"+name+": "+err.Error())
		s.redirect(w, r, "/forgejo/repos")
		return
	}
	if !forgejo.SameHost(c.Base, repo.CloneURL) || !validRepoURL(repo.CloneURL) {
		s.setFlash(w, r, "error", "Forgejo returned a clone URL that is not on the instance; set ROOT_URL on the server.")
		s.redirect(w, r, "/forgejo/repos")
		return
	}
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, have := range projects {
		if o, n, ok := c.RepoName(have.RepoURL); ok && strings.EqualFold(o+"/"+n, repo.FullName) {
			s.setFlash(w, r, "warn", repo.FullName+" already belongs to project \""+have.Name+"\".")
			s.redirect(w, r, "/projects/"+strconv.FormatInt(have.ID, 10))
			return
		}
	}
	branch := repo.DefaultBranch
	if !validBranchName(branch) {
		branch = "main"
	}
	p := store.Project{
		Name:          truncateRunes(repo.Name, 100),
		RepoURL:       repo.CloneURL,
		DefaultBranch: branch,
		Description:   truncateRunes(repo.Description, 2000),
		GitPush:       true, // pushing still needs a person to confirm each push
	}
	id, err := s.store.CreateProject(ctx, p)
	if errors.Is(err, store.ErrConflict) {
		p.Name = truncateRunes(repo.Owner.Login+"-"+repo.Name, 100)
		id, err = s.store.CreateProject(ctx, p)
	}
	if errors.Is(err, store.ErrConflict) {
		s.setFlash(w, r, "error", "A project named \""+p.Name+"\" already exists.")
		s.redirect(w, r, "/forgejo/repos")
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(ctx, id, "info", "project.imported", "Project \""+p.Name+"\" created from Forgejo repository "+repo.FullName)
	s.seedProjectWorkflows(ctx, id)
	back := "/projects/" + strconv.FormatInt(id, 10)
	if repo.Empty {
		s.setFlash(w, r, "ok", "Project created. The repository is empty, so nothing was imported.")
		s.redirect(w, r, back)
		return
	}
	s.connectImport(w, r, id) // the import wizard (issue #170)
}

// ---- Webhook registration -----------------------------------------------

var forgejoHookEvents = []string{"push", "issues", "pull_request"}

func (s *Server) handleForgejoHook(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), forgejoTimeout)
	defer cancel()
	panel := func(msg, warning string) {
		cur, err := s.store.GetWorkflow(r.Context(), wf.ID)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		hp := s.webhookPanel(r, cur)
		hp.Message, hp.Warning = msg, warning
		if !wantsFragment(r) {
			if warning != "" {
				s.setFlash(w, r, "error", warning)
			} else {
				s.setFlash(w, r, "ok", msg)
			}
			s.redirect(w, r, "/workflows/"+strconv.FormatInt(wf.ID, 10))
			return
		}
		s.fragment(w, r, http.StatusOK, "workflow", "webhook-panel", hp)
	}
	p, err := s.store.GetProject(r.Context(), wf.ProjectID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	c, owner, repo, ok := s.projectForgejoRepo(ctx, p)
	if !ok {
		panel("", "The project's repository is not on the configured Forgejo instance.")
		return
	}
	_ = r.ParseForm()
	var events []string
	for _, e := range r.PostForm["event"] {
		if slices.Contains(forgejoHookEvents, e) && !slices.Contains(events, e) {
			events = append(events, e)
		}
	}
	if len(events) == 0 {
		panel("", "Choose at least one event.")
		return
	}
	target := fmt.Sprintf("%s/hooks/workflows/%d", s.baseURL(r), wf.ID)
	if u, err := url.Parse(target); err != nil || u.Host == "" {
		panel("", "Set AGENTFLOW_BASE_URL so Forgejo knows where to send events.")
		return
	}
	if !wf.WebhookEnabled {
		if err := s.store.SetWebhookEnabled(r.Context(), wf.ID, true); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	hooks, err := c.Hooks(ctx, owner, repo)
	if err != nil {
		panel("", "Could not list the repository's webhooks: "+err.Error())
		return
	}
	verb := "Registered"
	var hookErr error
	existing := int64(0)
	for _, h := range hooks {
		if h.Config["url"] == target {
			existing = h.ID
		}
	}
	if existing != 0 {
		verb = "Updated"
		_, hookErr = c.EditHook(ctx, owner, repo, existing, target, wf.WebhookToken, events)
	} else {
		_, hookErr = c.CreateHook(ctx, owner, repo, target, wf.WebhookToken, events)
	}
	if hookErr != nil {
		panel("", "Could not register the webhook on "+owner+"/"+repo+": "+hookErr.Error())
		return
	}
	msg := fmt.Sprintf("%s the webhook on %s/%s for %s events; the webhook is enabled.", verb, owner, repo, strings.Join(events, ", "))
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "webhook.forgejo", msg+" (workflow \""+wf.Name+"\")")
	if s.cfg.BaseURL == "" {
		msg += " AGENTFLOW_BASE_URL is not set, so the address was taken from this request; check it is reachable from Forgejo."
	}
	panel(msg, "")
}

// ---- Ticket mirroring ---------------------------------------------------

// ticketIssueBody is the issue text for a mirrored ticket.
func ticketIssueBody(t store.Ticket) string {
	var b strings.Builder
	if strings.TrimSpace(t.Body) != "" {
		b.WriteString(t.Body)
		b.WriteString("\n\n")
	}
	b.WriteString("---\n")
	fmt.Fprintf(&b, "Copperforge ticket #%d · type: %s · priority: %s", t.ID, t.Type, t.Priority)
	if t.Submitter != "" {
		fmt.Fprintf(&b, " · submitted by %s through the ticket portal", t.Submitter)
	}
	return b.String()
}

// mirrorTicket creates the Forgejo issue for a ticket when mirroring is on
// (or force is set, for the manual button) and the project's repository is
// on the instance. Failures are stored on the ticket, never returned to the
// submitter.
func (s *Server) mirrorTicket(ctx context.Context, ticketID int64, force bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgejoTimeout)
	defer cancel()
	t, err := s.store.GetTicket(ctx, ticketID)
	if err != nil || t.ForgeIssue != 0 {
		return err
	}
	c, f, err := s.forgejoClient(ctx)
	if err != nil || c == nil || (!f.MirrorTickets && !force) {
		return err
	}
	p, err := s.store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return err
	}
	owner, repo, ok := c.RepoName(p.RepoURL)
	if !ok {
		if force {
			return errors.New("the project's repository is not on the configured Forgejo instance")
		}
		return nil
	}
	is, err := c.CreateIssue(ctx, owner, repo, t.Title, ticketIssueBody(t))
	if err != nil {
		_ = s.store.SetTicketForgeError(ctx, t.ID, err.Error())
		_ = s.store.AddProjectEvent(ctx, t.ProjectID, "warn", "ticket.mirror_failed",
			fmt.Sprintf("Ticket #%d could not be mirrored to %s/%s: %s", t.ID, owner, repo, err))
		return err
	}
	if err := s.store.SetTicketForgeIssue(ctx, t.ID, owner+"/"+repo, is.Number, is.HTMLURL); err != nil {
		return err
	}
	_ = s.store.AddProjectEvent(ctx, t.ProjectID, "info", "ticket.mirrored",
		fmt.Sprintf("Ticket #%d mirrored to %s/%s issue #%d", t.ID, owner, repo, is.Number))
	if t.Status == "resolved" || t.Status == "closed" {
		return s.syncTicketState(ctx, t.ID)
	}
	return nil
}

// mirroredTicket returns the ticket and an instance client when the ticket
// has a Forgejo issue and the integration is still configured.
func (s *Server) mirroredTicket(ctx context.Context, ticketID int64) (store.Ticket, *forgejo.Client, string, string, bool) {
	t, err := s.store.GetTicket(ctx, ticketID)
	if err != nil || t.ForgeIssue == 0 {
		return t, nil, "", "", false
	}
	c, _, err := s.forgejoClient(ctx)
	if err != nil || c == nil {
		return t, nil, "", "", false
	}
	owner, repo, ok := strings.Cut(t.ForgeRepo, "/")
	return t, c, owner, repo, ok
}

// syncTicketState opens or closes the mirrored issue to match the ticket.
func (s *Server) syncTicketState(ctx context.Context, ticketID int64) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgejoTimeout)
	defer cancel()
	t, c, owner, repo, ok := s.mirroredTicket(ctx, ticketID)
	if !ok {
		return nil
	}
	state := "open"
	if t.Status == "resolved" || t.Status == "closed" {
		state = "closed"
	}
	err := c.SetIssueState(ctx, owner, repo, t.ForgeIssue, state)
	s.recordMirrorResult(ctx, t, err)
	return err
}

// mirrorComment copies a ticket comment to the mirrored issue.
func (s *Server) mirrorComment(ctx context.Context, ticketID int64, author, body string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), forgejoTimeout)
	defer cancel()
	t, c, owner, repo, ok := s.mirroredTicket(ctx, ticketID)
	if !ok {
		return nil
	}
	err := c.CreateComment(ctx, owner, repo, t.ForgeIssue, "**"+author+"** (via the Copperforge ticket portal):\n\n"+body)
	s.recordMirrorResult(ctx, t, err)
	return err
}

func (s *Server) recordMirrorResult(ctx context.Context, t store.Ticket, err error) {
	if err == nil {
		if t.ForgeError != "" {
			_ = s.store.SetTicketForgeError(ctx, t.ID, "")
		}
		return
	}
	_ = s.store.SetTicketForgeError(ctx, t.ID, err.Error())
	_ = s.store.AddProjectEvent(ctx, t.ProjectID, "warn", "ticket.mirror_failed",
		fmt.Sprintf("Ticket #%d: updating %s issue #%d failed: %s", t.ID, t.ForgeRepo, t.ForgeIssue, err))
}

// handleTicketMirror mirrors a ticket on demand (the ticket page's button).
func (s *Server) handleTicketMirror(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	if err := s.mirrorTicket(r.Context(), t.ID, true); err != nil {
		s.setFlash(w, r, "error", "Could not mirror the ticket: "+err.Error())
	} else {
		s.setFlash(w, r, "ok", "Ticket mirrored to Forgejo.")
	}
	s.redirect(w, r, "/tickets/"+itoa64(t.ID))
}

// forgejoTicketInfo tells the ticket page whether mirroring is possible.
func (s *Server) canMirrorTicket(ctx context.Context, t store.Ticket) bool {
	if t.ForgeIssue != 0 {
		return false
	}
	p, err := s.store.GetProject(ctx, t.ProjectID)
	if err != nil {
		return false
	}
	_, _, _, ok := s.projectForgejoRepo(ctx, p)
	return ok
}
