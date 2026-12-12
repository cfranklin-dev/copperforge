package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/store"
)

// The MCP server (issue #174): Claude Code and other MCP clients work on
// the projects through POST /mcp. It is off until an administrator turns
// it on in Settings. Requests carry an administrator's token; cookies are
// ignored. The tools (mcp_tools.go) read through the store and act through
// the UI's own routes (Server.act), so every check, event and review
// behind a button applies to them too.

const (
	mcpPath = "/mcp"
	// mcpTokenPrefix makes a leaked token recognisable.
	mcpTokenPrefix = "cfmcp_"
	maxMCPTokens   = 50
	maxMCPBody     = 8 << 20 // commit_files carries whole files
)

func (s *Server) mcpEnabled(ctx context.Context) bool {
	v, _, err := s.store.GetSetting(ctx, store.SettingMCPEnabled)
	return err == nil && v == "true"
}

// handleMCP authenticates an MCP request and serves it as the token's
// administrator.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.mcpEnabled(r.Context()) {
		http.Error(w, "the MCP server is turned off (Settings, Claude Code)", http.StatusNotFound)
		return
	}
	// Browsers send Origin: no other site's page may talk to this server.
	if r.Header.Get("Origin") != "" && !s.sameOrigin(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	scheme, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	tok = strings.TrimSpace(tok)
	denied := func() {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "missing or invalid token: make one in Copperforge's Settings", http.StatusUnauthorized)
	}
	if !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(tok, mcpTokenPrefix) {
		denied()
		return
	}
	t, err := s.store.MCPTokenByHash(r.Context(), hashToken(tok))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Error("mcp token lookup", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// OwnerAdmin is read per request, so a demotion applies at once.
	if err != nil || !t.OwnerAdmin {
		s.log.Warn("refused mcp token", "ip", clientIP(r))
		denied()
		return
	}
	r = withSession(r, &session{UserID: t.UserID, UserName: t.Owner, Admin: t.UserID != 0, MCP: t.Name})
	s.mcpServer(strings.TrimRight(s.baseURL(r), "/")).ServeHTTP(w, r)
}

// viaMCP reports whether the request came through the MCP server: an agent
// acts, with an administrator's token.
func viaMCP(ctx context.Context) bool {
	sess := sessionFrom(ctx)
	return sess != nil && sess.MCP != ""
}

// mcpSettingsView is the Claude Code card on Settings.
type mcpSettingsView struct {
	Enabled bool
	URL     string
	Tokens  []store.MCPToken
	// NewToken is a token just made, shown this once.
	NewToken string
	Name     string
	Error    string
}

// Command is the command that adds the server to Claude Code.
func (v mcpSettingsView) Command() string {
	return "claude mcp add --transport http --scope user copperforge " + v.URL + ` --header "Authorization: Bearer ` + v.NewToken + `"`
}

// mcpURL is the server's address as the browser reaches Copperforge.
func (s *Server) mcpURL(r *http.Request) string {
	return strings.TrimRight(s.baseURL(r), "/") + mcpPath
}

func (s *Server) mcpSettings(ctx context.Context) (mcpSettingsView, error) {
	tokens, err := s.store.ListMCPTokens(ctx)
	return mcpSettingsView{Enabled: s.mcpEnabled(ctx), Tokens: tokens}, err
}

// renderMCPSettings re-renders the card after one of its actions.
func (s *Server) renderMCPSettings(w http.ResponseWriter, r *http.Request, status int, change func(*mcpSettingsView)) {
	v, err := s.mcpSettings(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.URL = s.mcpURL(r)
	if change != nil {
		change(&v)
	}
	w.Header().Set("Cache-Control", "no-store")
	s.fragment(w, r, status, "settings", "settings-mcp", v)
}

func (s *Server) handleMCPToggle(w http.ResponseWriter, r *http.Request) {
	on := r.PostFormValue("enabled") == "true"
	if err := s.store.SetSetting(r.Context(), store.SettingMCPEnabled, strconv.FormatBool(on)); err != nil {
		s.serverError(w, r, err)
		return
	}
	state := map[bool]string{true: "on", false: "off"}[on]
	_ = s.store.AddEvent(r.Context(), 0, "warn", "settings.mcp", "MCP server turned "+state)
	s.renderMCPSettings(w, r, http.StatusOK, nil)
}

// handleMCPTokenCreate makes a token for the administrator who asks and
// shows it once; only its hash is stored.
func (s *Server) handleMCPTokenCreate(w http.ResponseWriter, r *http.Request) {
	f := newForm(r)
	name := f.text("name", "Name", true, 60)
	fail := func(msg string) {
		s.renderMCPSettings(w, r, http.StatusUnprocessableEntity, func(v *mcpSettingsView) { v.Name, v.Error = name, msg })
	}
	if f.Errors.any() {
		fail(f.Errors["name"])
		return
	}
	tokens, err := s.store.ListMCPTokens(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(tokens) >= maxMCPTokens {
		fail("Revoke a token first: there are already " + strconv.Itoa(maxMCPTokens) + ".")
		return
	}
	tok := mcpTokenPrefix + randomToken(32)
	if _, err := s.store.CreateMCPToken(r.Context(), sessionFrom(r.Context()).UserID, name, hashToken(tok)); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "warn", "settings.mcp_token", "MCP token \""+name+"\" created")
	s.renderMCPSettings(w, r, http.StatusOK, func(v *mcpSettingsView) { v.NewToken = tok })
}

func (s *Server) handleMCPTokenRevoke(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	t, err := s.store.DeleteMCPToken(r.Context(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	if err == nil {
		_ = s.store.AddEvent(r.Context(), 0, "warn", "settings.mcp_token", "MCP token \""+t.Name+"\" revoked")
	}
	s.renderMCPSettings(w, r, http.StatusOK, nil)
}

// ---- Acting through the UI's routes ---------------------------------------

// actResult is how a route answered.
type actResult struct {
	Message  string
	Location string // where it would send the browser
	Failed   bool
}

type actErrorKey struct{}

// act posts a form to one of the UI's own routes with ctx's session, as if
// its administrator had pressed the button. It skips the middleware (the
// token is the authentication, and there is no CSRF without cookies) and
// nothing else.
func (s *Server) act(ctx context.Context, path string, form url.Values) actResult {
	var msg string
	ctx = context.WithValue(ctx, actErrorKey{}, &msg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(form.Encode()))
	if err != nil {
		return actResult{Message: err.Error(), Failed: true}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := &discardResponse{header: http.Header{}, status: http.StatusOK}
	s.mux.ServeHTTP(rec, req)
	res := actResult{Message: msg, Location: rec.header.Get("Location"), Failed: rec.status >= 400}
	for _, c := range (&http.Response{Header: rec.header}).Cookies() {
		if v, err := url.QueryUnescape(c.Value); c.Name == flashCookie && err == nil {
			if kind, text, ok := cutPipe(v); ok {
				res.Message, res.Failed = text, res.Failed || kind == "error"
			}
		}
	}
	if res.Message == "" && res.Failed {
		res.Message = "Copperforge refused the request (" + http.StatusText(rec.status) + ")."
	}
	return res
}

// noteActError hands an error page's message to act.
func noteActError(ctx context.Context, msg string) {
	if p, ok := ctx.Value(actErrorKey{}).(*string); ok {
		*p = msg
	}
}

// discardResponse keeps a response's status and headers.
type discardResponse struct {
	header http.Header
	status int
	wrote  bool
}

func (d *discardResponse) Header() http.Header { return d.header }

func (d *discardResponse) WriteHeader(code int) {
	if !d.wrote {
		d.status, d.wrote = code, true
	}
}

func (d *discardResponse) Write(b []byte) (int, error) {
	d.wrote = true
	return len(b), nil
}

// mcpTime formats a time for a tool result.
func mcpTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
