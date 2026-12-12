package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

const maxWebhookBody = 1 << 20

// verifyWebhook accepts either a bearer/header token or an HMAC-SHA256
// signature of the body keyed with the token (GitHub, Gitea and Forgejo
// "secret" webhooks).
func verifyWebhook(r *http.Request, body []byte, token string) bool {
	eq := func(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
	if t := r.Header.Get("X-AgentFlow-Token"); t != "" {
		return eq(t, token)
	}
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		return eq(strings.TrimPrefix(auth, "Bearer "), token)
	}
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	if sig := r.Header.Get("X-Hub-Signature-256"); sig != "" {
		return eq(strings.TrimPrefix(sig, "sha256="), want)
	}
	for _, h := range []string{"X-Forgejo-Signature", "X-Gitea-Signature"} {
		if sig := r.Header.Get(h); sig != "" {
			return eq(sig, want)
		}
	}
	return false
}

type webhookResponse struct {
	RunID  int64  `json:"run_id,omitempty"`
	URL    string `json:"url,omitempty"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleWebhook starts a run from an external system (CI, git forge).
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusNotFound, webhookResponse{Status: "error", Error: "not found"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxWebhookBody+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Error: "could not read body"})
		return
	}
	if len(body) > maxWebhookBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, webhookResponse{Status: "error", Error: "body too large (1 MiB max)"})
		return
	}
	wf, err := s.store.GetWorkflow(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, webhookResponse{Status: "error", Error: "not found"})
		return
	}
	if err != nil {
		s.log.Error("webhook: load workflow", "err", err)
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Error: "internal error"})
		return
	}
	if !verifyWebhook(r, body, wf.WebhookToken) {
		s.log.Warn("webhook: invalid credentials", "workflow", wf.ID, "ip", clientIP(r))
		writeJSON(w, http.StatusUnauthorized, webhookResponse{Status: "error", Error: "invalid token or signature"})
		return
	}
	if !wf.WebhookEnabled {
		writeJSON(w, http.StatusForbidden, webhookResponse{Status: "error", Error: "webhook trigger is disabled for this workflow"})
		return
	}

	event := firstHeader(r, "X-Forgejo-Event", "X-Gitea-Event", "X-GitHub-Event")
	if event == "ping" {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "pong"})
		return
	}
	input, skip := webhookInput(event, r.Header.Get("Content-Type"), body)
	if skip == "" && s.isProdPush(r.Context(), wf.ProjectID, body) {
		// Promotions push the prod branch (issue #111); reacting would
		// start runs for work that is already merged.
		skip = "push to the project's prod branch does not trigger runs"
	}
	if skip == "" && s.ownPushes.has(wf.ProjectID, pushHead(body)) {
		// Automatic sync's own push (issue #141): a workflow ending in a
		// merge would otherwise restart itself on every run.
		skip = "push made by Copperforge's automatic sync does not trigger runs"
	}
	if skip != "" {
		writeJSON(w, http.StatusOK, webhookResponse{Status: "ignored", Error: skip})
		return
	}
	vars, err := webhookVariables(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Error: err.Error()})
		return
	}

	queued, err := s.store.CountQueuedRuns(r.Context(), wf.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Error: "internal error"})
		return
	}
	if queued >= store.MaxQueuedPerWorkflow {
		writeJSON(w, http.StatusTooManyRequests, webhookResponse{Status: "error", Error: "too many queued runs for this workflow"})
		return
	}
	runID, err := s.startRun(r, wf, "webhook", input, vars)
	if errors.Is(err, store.ErrWorkflowDisabled) {
		writeJSON(w, http.StatusForbidden, webhookResponse{Status: "error", Error: "workflow is disabled"})
		return
	}
	if errors.Is(err, store.ErrNoSteps) {
		writeJSON(w, http.StatusConflict, webhookResponse{Status: "error", Error: "workflow has no steps"})
		return
	}
	if errors.Is(err, store.ErrInvalidVariable) {
		writeJSON(w, http.StatusBadRequest, webhookResponse{Status: "error", Error: err.Error()})
		return
	}
	if err != nil {
		s.log.Error("webhook: start run", "err", err)
		writeJSON(w, http.StatusInternalServerError, webhookResponse{Status: "error", Error: "internal error"})
		return
	}
	writeJSON(w, http.StatusAccepted, webhookResponse{Status: "queued", RunID: runID,
		URL: fmt.Sprintf("%s/runs/%d", s.baseURL(r), runID)})
}

func firstHeader(r *http.Request, names ...string) string {
	for _, n := range names {
		if v := r.Header.Get(n); v != "" {
			return strings.ToLower(v)
		}
	}
	return ""
}

// forgePayload covers the fields Copperforge reads from GitHub/Gitea/Forgejo
// push and issue events.
type forgePayload struct {
	Input      *string `json:"input"`
	Ref        string  `json:"ref"`
	CompareURL string  `json:"compare_url"`
	Compare    string  `json:"compare"`
	Action     string  `json:"action"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Pusher struct {
		Name     string `json:"name"`
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"pusher"`
	Commits []struct {
		ID      string `json:"id"`
		Message string `json:"message"`
		URL     string `json:"url"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commits"`
	Issue *struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	} `json:"issue"`
}

// webhookInput derives the run input from the request body. It returns a
// non-empty skip reason for events that should not start a run.
func webhookInput(event, contentType string, body []byte) (string, string) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", ""
	}
	if !strings.Contains(contentType, "json") && trimmed[0] != '{' {
		return string(trimmed), "" // plain text body is the input
	}
	var p forgePayload
	if err := json.Unmarshal(trimmed, &p); err != nil {
		return string(trimmed), ""
	}
	if p.Input != nil {
		return strings.TrimSpace(*p.Input), ""
	}

	var b strings.Builder
	switch {
	case p.Issue != nil && (event == "issues" || event == ""):
		if p.Action != "" && p.Action != "opened" && p.Action != "reopened" {
			return "", "issue action " + p.Action + " does not trigger runs"
		}
		fmt.Fprintf(&b, "Issue #%d in %s: %s\n", p.Issue.Number, p.Repository.FullName, p.Issue.Title)
		if p.Issue.HTMLURL != "" {
			fmt.Fprintf(&b, "%s\n", p.Issue.HTMLURL)
		}
		if body := strings.TrimSpace(p.Issue.Body); body != "" {
			fmt.Fprintf(&b, "\n%s\n", body)
		}
	case p.Ref != "":
		if strings.HasPrefix(p.Ref, gitrepo.BranchRefPrefix) {
			// Copperforge pushes run branches; reacting to them would loop.
			return "", "push to an Copperforge run branch does not trigger runs"
		}
		if len(p.Commits) == 0 {
			return "", "push without commits (branch deletion or tag) does not trigger runs"
		}
		pusher := firstNonEmpty(p.Pusher.Username, p.Pusher.Login, p.Pusher.Name)
		fmt.Fprintf(&b, "Push to %s (%s)", p.Repository.FullName, strings.TrimPrefix(p.Ref, "refs/heads/"))
		if pusher != "" {
			fmt.Fprintf(&b, " by %s", pusher)
		}
		b.WriteString("\n\nCommits:\n")
		for _, c := range p.Commits {
			short := c.ID
			if len(short) > 10 {
				short = short[:10]
			}
			fmt.Fprintf(&b, "- %s %s (%s)\n", short, strings.TrimSpace(c.Message), c.Author.Name)
		}
		if u := firstNonEmpty(p.CompareURL, p.Compare); u != "" {
			fmt.Fprintf(&b, "\nCompare: %s\n", u)
		}
	default:
		pretty, err := json.MarshalIndent(json.RawMessage(trimmed), "", "  ")
		if err != nil {
			return string(trimmed), ""
		}
		return string(pretty), ""
	}
	return strings.TrimSpace(b.String()), ""
}

// webhookVariables reads the optional "variables" object of a JSON body
// ({"input": "…", "variables": {"mode": "full"}}). Strings, numbers and
// booleans are accepted as values. Forge events carry no variables, so their
// runs use the defaults.
func webhookVariables(body []byte) (map[string]string, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil
	}
	var p struct {
		Variables map[string]json.RawMessage `json:"variables"`
	}
	if err := json.Unmarshal(trimmed, &p); err != nil || p.Variables == nil {
		return nil, nil // not JSON, or no variables: handled as input only
	}
	out := make(map[string]string, len(p.Variables))
	for name, raw := range p.Variables {
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("variable %s: %v", name, err)
		}
		switch x := v.(type) {
		case string:
			out[name] = x
		case float64, bool:
			out[name] = strings.TrimSpace(string(raw))
		default:
			return nil, fmt.Errorf("variable %s must be a string, number or boolean", name)
		}
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// baseURL returns the externally visible origin of the app.
func (s *Server) baseURL(r *http.Request) string {
	if s.cfg.BaseURL != "" {
		return s.cfg.BaseURL
	}
	scheme := "http"
	if isHTTPS(r) {
		scheme = "https"
	}
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}
	return scheme + "://" + host
}

// ---- Webhook settings on the workflow page ------------------------------

type webhookPanel struct {
	Workflow store.Workflow
	URL      string
	Message  string
	Warning  string
	// ForgejoRepo is "owner/repo" when the project's repository is on the
	// global Forgejo instance, so the webhook can be registered there (issue #27).
	ForgejoRepo string
	HookEvents  []string
}

func (s *Server) webhookPanel(r *http.Request, wf store.Workflow) webhookPanel {
	hp := webhookPanel{Workflow: wf, URL: fmt.Sprintf("%s/hooks/workflows/%d", s.baseURL(r), wf.ID), HookEvents: forgejoHookEvents}
	if p, err := s.store.GetProject(r.Context(), wf.ProjectID); err == nil {
		if _, owner, repo, ok := s.projectForgejoRepo(r.Context(), p); ok {
			hp.ForgejoRepo = owner + "/" + repo
		}
	}
	return hp
}

func (s *Server) handleWebhookToggle(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	enable := !wf.WebhookEnabled
	if err := s.store.SetWebhookEnabled(r.Context(), wf.ID, enable); err != nil {
		s.serverError(w, r, err)
		return
	}
	state := "disabled"
	if enable {
		state = "enabled"
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "webhook.toggled", fmt.Sprintf("Webhook for %s %s", wf.Name, state))
	wf.WebhookEnabled = enable
	s.toast(w, "Webhook "+state+".")
	s.fragment(w, r, http.StatusOK, "workflow", "webhook-panel", s.webhookPanel(r, wf))
}

func (s *Server) handleWebhookRotate(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	tok, err := s.store.RotateWebhookToken(r.Context(), wf.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "warn", "webhook.rotated", "Webhook token rotated for "+wf.Name)
	wf.WebhookToken = tok
	s.toast(w, "Webhook token rotated. Update your senders.")
	s.fragment(w, r, http.StatusOK, "workflow", "webhook-panel", s.webhookPanel(r, wf))
}

// isProdPush reports whether a webhook body is a push to the project's prod
// branch (issue #111) after Copperforge created that branch by promoting.
func (s *Server) isProdPush(ctx context.Context, projectID int64, body []byte) bool {
	var p struct {
		Ref string `json:"ref"`
	}
	if json.Unmarshal(body, &p) != nil || p.Ref == "" {
		return false
	}
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	// Only once Copperforge promoted (it has the prod branch): a project
	// that never did may have its own prod branch feeding a workflow.
	return err == nil && p.Ref == "refs/heads/"+cfg.ProdBranch && s.repos.Manager().HasBranch(projectID, cfg.ProdBranch)
}
