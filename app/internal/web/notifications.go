package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"copperforge/internal/notify"
	"copperforge/internal/store"
)

// ---- Outbound run notifications (issue #91) -----------------------------

// runNotifier is the engine's Notifier: it resolves the project's target and
// sends in the background, so a slow receiver never holds up a run.
type runNotifier struct{ s *Server }

// RunEvent implements engine.Notifier.
func (n runNotifier) RunEvent(ctx context.Context, run store.Run, event string) {
	s := n.s
	t, ok, err := s.store.ResolveNotifyTarget(ctx, run.ProjectID)
	if err != nil {
		s.log.Error("notify: resolve target", "run", run.ID, "err", err)
		return
	}
	if !ok || !t.Wants(event) {
		return
	}
	msg := s.notifyMessage(ctx, run, event)
	s.sendNotification(t, msg)
}

// sendNotification delivers msg in the background (under the server's
// background context, so shutdown waits for it) and logs a failure as a
// project event. The event never names the URL or token.
func (s *Server) sendNotification(t store.NotifyTarget, msg notify.Message) {
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		ctx, cancel := context.WithTimeout(s.chatCtx, 15*time.Second)
		defer cancel()
		if err := s.notifier.Send(ctx, notify.Target{Kind: t.Kind, URL: t.URL, Token: t.Token}, msg); err != nil {
			s.log.Warn("notification failed", "run", msg.RunID, "kind", t.Kind, "err", err)
			_ = s.store.AddProjectEvent(context.WithoutCancel(ctx), msg.ProjectID, "warn", "notify.failed",
				fmt.Sprintf("%s notification for run #%d (%s) failed: %v", t.Kind, msg.RunID, msg.Event, err))
		}
	}()
}

// notifyMessage builds the message for a run event: link, workflow, project,
// trigger and status only (never input, output, errors or ticket text).
func (s *Server) notifyMessage(ctx context.Context, run store.Run, event string) notify.Message {
	status := strings.TrimPrefix(event, "run.")
	m := notify.Message{Event: event, Status: status, RunID: run.ID, RunPath: fmt.Sprintf("/runs/%d", run.ID),
		Workflow: run.WorkflowName, WorkflowID: run.WorkflowID, Project: run.ProjectName, ProjectID: run.ProjectID, Trigger: run.Trigger}
	if base := s.notifyBaseURL(ctx); base != "" {
		m.RunURL = base + m.RunPath
	}
	return m
}

// notifyBaseURL is the origin for links in notifications: AGENTFLOW_BASE_URL,
// else the address saved with the notification settings.
func (s *Server) notifyBaseURL(ctx context.Context) string {
	if s.cfg.BaseURL != "" {
		return s.cfg.BaseURL
	}
	v, _, _ := s.store.GetSetting(ctx, store.SettingNotifyBaseURL)
	return v
}

// notifyView is a target as the forms show it: never the URL or token.
type notifyView struct {
	ProjectID int64
	Mode      string // project forms: "global", "off" or "custom"
	Kind      string // "" (none), webhook, ntfy or gotify
	Host      string // host of the saved URL, for recognition
	URLSet    bool
	TokenSet  bool
	Events    map[string]bool
	Global    *notifyView // the global target, on project forms
	BaseURL   string      // link origin in use
	BaseEnv   bool        // AGENTFLOW_BASE_URL is set
	Message   string
	Error     string
	Errors    formErrors
	EventList []string
}

func newNotifyView(t *store.NotifyTarget) notifyView {
	v := notifyView{Events: map[string]bool{}, Errors: formErrors{}, EventList: notify.Events, Mode: "global"}
	if t == nil {
		for _, e := range []string{notify.EventAwaitingApproval, notify.EventFailed} {
			v.Events[e] = true
		}
		return v
	}
	v.ProjectID, v.Mode = t.ProjectID, "custom"
	if t.Kind == notify.KindOff {
		v.Mode = "off"
	} else {
		v.Kind = t.Kind
	}
	v.URLSet, v.TokenSet = t.URL != "", t.Token != ""
	if u, err := url.Parse(t.URL); err == nil {
		v.Host = u.Host
	}
	for _, e := range t.Events {
		v.Events[e] = true
	}
	return v
}

func (s *Server) loadNotifyView(ctx context.Context, projectID int64) (notifyView, error) {
	var v notifyView
	t, err := s.store.GetNotifyTarget(ctx, projectID)
	switch {
	case err == nil:
		v = newNotifyView(&t)
	case errors.Is(err, store.ErrNotFound):
		v = newNotifyView(nil)
	default:
		return v, err
	}
	v.ProjectID = projectID
	v.BaseURL, v.BaseEnv = s.notifyBaseURL(ctx), s.cfg.BaseURL != ""
	if projectID != 0 {
		g, err := s.loadNotifyView(ctx, 0)
		if err != nil {
			return v, err
		}
		v.Global = &g
	}
	return v, nil
}

// notifyTargetFromForm validates a target form. Blank URL and token fields
// keep the saved values (they are write-only). It returns ok=false with
// v.Errors filled on invalid input.
func notifyTargetFromForm(f formData, prev *store.NotifyTarget, v *notifyView) (store.NotifyTarget, bool) {
	t := store.NotifyTarget{ProjectID: v.ProjectID, Kind: f.Get("kind")}
	if prev != nil && prev.Kind != notify.KindOff {
		t.URL, t.Token = prev.URL, prev.Token
	}
	if u := strings.TrimSpace(f.Get("url")); u != "" {
		if err := notify.ValidateURL(u); err != nil {
			v.Errors["url"] = "The address " + err.Error() + "."
		} else if len(u) > 2000 {
			v.Errors["url"] = "The address is too long (2,000 characters max)."
		}
		t.URL = u
	}
	if tok := strings.TrimSpace(f.Get("token")); tok != "" {
		if len(tok) > 500 || strings.ContainsAny(tok, " \t\r\n") {
			v.Errors["token"] = "The token must be one word of at most 500 characters."
		}
		t.Token = tok
	}
	if f.checked("clear_token") {
		t.Token = ""
	}
	// Like the Forgejo token: a saved token never follows the target to a
	// new address or service, or anyone who can edit the form could send it
	// elsewhere with "Send a test".
	if prev != nil && prev.Token != "" && t.Token == prev.Token && (t.URL != prev.URL || t.Kind != prev.Kind) {
		v.Errors["token"] = "Enter the token again (or tick Remove the saved token) when changing the address or service."
	}
	for _, e := range notify.Events {
		if f.checked("event." + e) {
			t.Events = append(t.Events, e)
		}
	}
	switch t.Kind {
	case notify.KindWebhook, notify.KindNtfy:
	case notify.KindGotify:
		if t.Token == "" {
			v.Errors["token"] = "Gotify needs an application token."
		}
	default:
		v.Errors["kind"] = "Choose a notification service."
	}
	if t.URL == "" {
		v.Errors["url"] = "Enter the address notifications are sent to."
	}
	if len(t.Events) == 0 {
		v.Errors["events"] = "Choose at least one event."
	}
	return t, !v.Errors.any()
}

// ---- Global settings ----------------------------------------------------

func (s *Server) renderNotifySettings(w http.ResponseWriter, r *http.Request, status int, v notifyView) {
	s.fragment(w, r, status, "settings", "notify-settings", v)
}

// handleNotifySettingsSave saves (or, with clear, removes) the global target.
func (s *Server) handleNotifySettingsSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	v, err := s.loadNotifyView(ctx, 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if f.checked("clear") {
		if err := s.store.DeleteNotifyTarget(ctx, 0); err != nil {
			s.serverError(w, r, err)
			return
		}
		_ = s.store.AddEvent(ctx, 0, "info", "settings.notifications", "Global run notifications removed")
		v, _ = s.loadNotifyView(ctx, 0)
		v.Message = "Notifications turned off."
		s.renderNotifySettings(w, r, http.StatusOK, v)
		return
	}
	var prev *store.NotifyTarget
	if t, err := s.store.GetNotifyTarget(ctx, 0); err == nil {
		prev = &t
	}
	t, ok := notifyTargetFromForm(f, prev, &v)
	base := ""
	if !v.BaseEnv {
		base = strings.TrimRight(strings.TrimSpace(f.Get("base_url")), "/")
		if base != "" {
			if err := notify.ValidateURL(base); err != nil {
				v.Errors["base_url"] = "The link address " + err.Error() + "."
				ok = false
			}
		}
	}
	if !ok {
		v.Kind = f.Get("kind")
		v.Error = "Not saved: check the fields below."
		s.renderNotifySettings(w, r, http.StatusUnprocessableEntity, v)
		return
	}
	if err := s.store.SaveNotifyTarget(ctx, t); err != nil {
		s.serverError(w, r, err)
		return
	}
	if !v.BaseEnv {
		if err := s.store.SetSetting(ctx, store.SettingNotifyBaseURL, base); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	_ = s.store.AddEvent(ctx, 0, "info", "settings.notifications", "Global run notifications set to "+t.Kind)
	v, _ = s.loadNotifyView(ctx, 0)
	v.Message = "Notification settings saved."
	s.renderNotifySettings(w, r, http.StatusOK, v)
}

// handleNotifyTest sends a test message to the global target or, with a
// project ID in the path, to that project's effective target.
func (s *Server) handleNotifyTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var projectID int64
	project := store.Project{Name: "Example project"}
	if r.PathValue("id") != "" {
		p, ok := s.loadProject(w, r)
		if !ok {
			return
		}
		projectID, project = p.ID, p
	}
	var t store.NotifyTarget
	var ok bool
	var err error
	if projectID == 0 {
		t, err = s.store.GetNotifyTarget(ctx, 0)
		ok = err == nil && t.URL != ""
	} else {
		t, ok, err = s.store.ResolveNotifyTarget(ctx, projectID)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	res := connTestData{}
	if !ok {
		res.Message = "No notifications are configured here."
	} else {
		msg := s.notifyMessage(ctx, store.Run{ID: 0, WorkflowName: "Example workflow", ProjectName: project.Name, ProjectID: projectID,
			Trigger: "manual"}, notify.EventFailed)
		msg.Test = true
		tctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		if err := s.notifier.Send(tctx, notify.Target{Kind: t.Kind, URL: t.URL, Token: t.Token}, msg); err != nil {
			res.Message = "Test notification failed: " + err.Error()
		} else {
			res.OK, res.Message = true, "Test notification sent."
		}
	}
	s.fragment(w, r, http.StatusOK, "settings", "notify-test", res)
}

// ---- Project override ---------------------------------------------------

// loadProject loads the project named by the {id} path value, rendering
// the error page when it does not exist.
func (s *Server) loadProject(w http.ResponseWriter, r *http.Request) (store.Project, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return store.Project{}, false
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return store.Project{}, false
	}
	return p, true
}

func (s *Server) renderNotifyProject(w http.ResponseWriter, r *http.Request, status int, v notifyView) {
	s.fragment(w, r, status, "project", "notify-project", v)
}

// handleNotifyProjectSave sets a project's override: use the global target
// (no override), off, or its own target.
func (s *Server) handleNotifyProjectSave(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	f := newForm(r)
	v, err := s.loadNotifyView(ctx, p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var desc string
	switch mode := f.Get("mode"); mode {
	case "global":
		err, desc = s.store.DeleteNotifyTarget(ctx, p.ID), "use the global settings"
	case "off":
		err, desc = s.store.SaveNotifyTarget(ctx, store.NotifyTarget{ProjectID: p.ID, Kind: notify.KindOff}), "off"
	case "custom":
		var prev *store.NotifyTarget
		if t, gerr := s.store.GetNotifyTarget(ctx, p.ID); gerr == nil {
			prev = &t
		}
		t, ok := notifyTargetFromForm(f, prev, &v)
		if !ok {
			v.Mode, v.Kind = mode, f.Get("kind")
			v.Error = "Not saved: check the fields below."
			s.renderNotifyProject(w, r, http.StatusUnprocessableEntity, v)
			return
		}
		err, desc = s.store.SaveNotifyTarget(ctx, t), t.Kind
	default:
		v.Error = "Choose how this project is notified."
		s.renderNotifyProject(w, r, http.StatusUnprocessableEntity, v)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "project.notifications", "Run notifications for "+p.Name+": "+desc)
	v, _ = s.loadNotifyView(ctx, p.ID)
	v.Message = "Notification settings saved."
	s.renderNotifyProject(w, r, http.StatusOK, v)
}
