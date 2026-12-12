package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"copperforge/internal/store"

	"golang.org/x/crypto/bcrypt"
)

// publicPath reports routes reachable without a session.
func publicPath(p string) bool {
	return p == "/healthz" || p == "/login" ||
		strings.HasPrefix(p, "/static/") ||
		strings.HasPrefix(p, "/hooks/") || // webhook endpoints authenticate with their own token
		strings.HasPrefix(p, "/design/") || // design sites: the HMAC token in the path is the credential (issue #68)
		strings.HasPrefix(p, "/agent/") || // node agents: join token or node key (issue #126, node_agent.go)
		p == mcpPath || // MCP clients: an administrator's token (issue #174, mcp.go)
		strings.HasPrefix(p, "/updater/") // the host updater: its token (issue #129, updater.go)
}

// csrfExempt reports routes that accept unsafe methods without a CSRF token.
func csrfExempt(p string) bool {
	return p == "/login" || p == mcpPath || strings.HasPrefix(p, "/hooks/") || strings.HasPrefix(p, "/agent/") || strings.HasPrefix(p, "/updater/")
}

// userPath reports routes a portal user (non-admin session) may reach.
// Everything else is administrator-only: default deny (issue #30).
func userPath(p string) bool {
	return publicPath(p) || p == "/logout" || p == "/portal" ||
		p == "/theme" || strings.HasPrefix(p, "/themes/") || // everyone picks a theme (issue #175)
		strings.HasPrefix(p, "/portal/")
}

func unsafeMethod(m string) bool {
	return m != http.MethodGet && m != http.MethodHead && m != http.MethodOptions
}

// authenticate loads the session and enforces login and CSRF protection.
func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Reject cross-site state changes outright (browsers send Sec-Fetch-Site).
		if unsafeMethod(r.Method) && r.Header.Get("Sec-Fetch-Site") == "cross-site" &&
			!strings.HasPrefix(r.URL.Path, "/hooks/") && !strings.HasPrefix(r.URL.Path, "/agent/") {
			http.Error(w, "cross-site request rejected", http.StatusForbidden)
			return
		}

		sess, err := s.loadSession(r)
		if err != nil {
			s.serverError(w, r, err)
			return
		}

		if sess == nil && s.cfg.AuthDisabled && !publicPath(r.URL.Path) {
			// The reverse proxy authenticates users; we still need a session
			// to carry the CSRF token.
			if sess, err = s.startSession(w, r, 0, false); err != nil {
				s.serverError(w, r, err)
				return
			}
			if unsafeMethod(r.Method) {
				// A brand-new session cannot carry a valid token yet.
				s.errorPage(w, r, http.StatusForbidden, "Your session was refreshed. Reload the page and try again.")
				return
			}
		}

		if sess == nil && !publicPath(r.URL.Path) {
			s.requireLogin(w, r)
			return
		}
		if sess != nil {
			r = withSession(r, sess)
		}
		if sess.isUser() && !userPath(r.URL.Path) {
			if r.Method == http.MethodGet && !isHTMX(r) {
				http.Redirect(w, r, "/portal", http.StatusSeeOther)
				return
			}
			s.errorPage(w, r, http.StatusForbidden, "This page is for administrators.")
			return
		}

		if unsafeMethod(r.Method) && !csrfExempt(r.URL.Path) {
			tok := r.Header.Get("X-CSRF-Token")
			// An instance import (issue #124) is a huge multipart body:
			// parsing it for the token would spool it into /tmp.
			if tok == "" && r.URL.Path != backupImportPath {
				tok = r.PostFormValue("csrf_token")
			}
			if sess == nil || subtle.ConstantTimeCompare([]byte(tok), []byte(sess.CSRFToken)) != 1 {
				s.errorPage(w, r, http.StatusForbidden, "Invalid or missing CSRF token. Reload the page and try again.")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) requireLogin(w http.ResponseWriter, r *http.Request) {
	target := "/login"
	if r.Method == http.MethodGet && r.URL.Path != "/" {
		target += "?next=" + url.QueryEscape(r.URL.RequestURI())
	}
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", target) // full reload to the login page
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// safeNext returns a local redirect target, defaulting to "/".
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.HasPrefix(next, "/\\") {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" || u.Scheme != "" {
		return "/"
	}
	return next
}

type loginData struct {
	Next     string
	Username string
	Error    string
}

// landing returns where a session goes after login: portal users only
// follow a next target inside the portal.
func landing(sess *session, next string) string {
	if sess.isUser() && next != "/portal" && !strings.HasPrefix(next, "/portal/") {
		return "/portal"
	}
	return next
}

func (s *Server) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthDisabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if sess := sessionFrom(r.Context()); sess != nil {
		http.Redirect(w, r, landing(sess, safeNext(r.URL.Query().Get("next"))), http.StatusSeeOther)
		return
	}
	s.loginPage(w, r, http.StatusOK, loginData{Next: safeNext(r.URL.Query().Get("next"))})
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request, status int, d loginData) {
	p := Page{Title: "Log in", Data: d}
	if err := s.tmpl.execute(w, status, "login", "layout", p); err != nil {
		s.serverError(w, r, err)
	}
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AuthDisabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	ip := clientIP(r)
	next := safeNext(r.PostFormValue("next"))
	username := strings.TrimSpace(r.PostFormValue("username"))
	// Failures count per client IP and account, so a successful login to one
	// account (say a portal user's own) never clears failures against
	// another, such as the administrator.
	key := ip + "|" + throttleAccount(username)

	if wait := s.throttle.blocked(key); wait > 0 {
		s.loginPage(w, r, http.StatusTooManyRequests, loginData{Next: next,
			Error: "Too many failed attempts. Try again in " + wait.Round(time.Minute).String() + "."})
		return
	}
	userID, admin, ok := s.checkLogin(r, username, r.PostFormValue("password"))
	if !ok {
		s.throttle.fail(key)
		s.log.Warn("failed login", "ip", ip, "username", truncateRunes(username, 64))
		s.loginPage(w, r, http.StatusUnauthorized, loginData{Next: next, Username: username, Error: "Incorrect user name or password."})
		return
	}
	s.throttle.reset(key)

	// Rotate: drop any pre-existing session before issuing a new one.
	if old := sessionFrom(r.Context()); old != nil {
		_ = s.store.DeleteSession(r.Context(), old.IDHash)
	}
	sess, err := s.startSession(w, r, userID, admin)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	actx := store.WithActor(r.Context(), sess.actor(username))
	switch {
	case admin:
		_ = s.store.AddEvent(actx, 0, "info", "auth.login", "Administrator \""+username+"\" logged in from "+ip)
	case userID != 0:
		_ = s.store.AddEvent(actx, 0, "info", "auth.login", "User \""+username+"\" logged in from "+ip)
	default:
		_ = s.store.AddEvent(actx, 0, "info", "auth.login", "Administrator logged in from "+ip)
	}
	http.Redirect(w, r, landing(sess, next), http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if sess := sessionFrom(r.Context()); sess != nil {
		_ = s.store.DeleteSession(r.Context(), sess.IDHash)
	}
	s.clearSessionCookie(w, r)
	if isHTMX(r) {
		w.Header().Set("HX-Redirect", "/login")
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// throttleAccount names the account a login targets: the administrator for
// a blank user name or "admin", otherwise the lower-cased user name.
func throttleAccount(username string) string {
	if username == "" || strings.EqualFold(username, reservedUsername) {
		return "admin"
	}
	return "user:" + strings.ToLower(truncateRunes(username, 64))
}

// dummyHash keeps the timing of unknown-user logins close to real ones.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("agentflow-dummy-password"), bcrypt.DefaultCost)

// checkLogin verifies credentials. A blank user name or "admin" means the
// env-configured administrator (user ID 0); anything else is a user, which
// admin reports to be an administrator (issue #86).
func (s *Server) checkLogin(r *http.Request, username, pw string) (userID int64, admin, ok bool) {
	if username == "" || strings.EqualFold(username, reservedUsername) {
		return 0, false, s.checkPassword(pw)
	}
	if pw == "" || len(pw) > maxPasswordBytes {
		return 0, false, false
	}
	id, hash, admin, err := s.store.UserLogin(r.Context(), username)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.log.Error("login lookup", "err", err)
		}
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pw))
		return 0, false, false
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) != nil {
		return 0, false, false
	}
	return id, admin, true
}

func (s *Server) checkPassword(pw string) bool {
	if pw == "" {
		return false
	}
	if s.cfg.AdminPasswordHash != "" {
		return bcrypt.CompareHashAndPassword([]byte(s.cfg.AdminPasswordHash), []byte(pw)) == nil
	}
	// Compare fixed-length digests so timing does not leak the password length.
	a := sha256.Sum256([]byte(pw))
	b := sha256.Sum256([]byte(s.cfg.AdminPassword))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// loginThrottle blocks an IP for a while after repeated failed logins.
type loginThrottle struct {
	mu       sync.Mutex
	attempts map[string]*attempt
	max      int
	window   time.Duration
	now      func() time.Time
}

type attempt struct {
	count int
	first time.Time
	until time.Time
}

func newLoginThrottle() *loginThrottle {
	return &loginThrottle{attempts: map[string]*attempt{}, max: 5, window: 15 * time.Minute, now: time.Now}
}

func (t *loginThrottle) blocked(ip string) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	a := t.attempts[ip]
	if a == nil {
		return 0
	}
	now := t.now()
	if wait := a.until.Sub(now); wait > 0 {
		return wait
	}
	if now.Sub(a.first) > t.window {
		delete(t.attempts, ip)
	}
	return 0
}

func (t *loginThrottle) fail(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	// Opportunistic cleanup keeps the map bounded.
	if len(t.attempts) > 10000 {
		for k, v := range t.attempts {
			if now.Sub(v.first) > t.window && now.After(v.until) {
				delete(t.attempts, k)
			}
		}
	}
	a := t.attempts[ip]
	if a == nil || now.Sub(a.first) > t.window {
		a = &attempt{first: now}
		t.attempts[ip] = a
	}
	a.count++
	if a.count >= t.max {
		a.until = now.Add(t.window)
	}
}

func (t *loginThrottle) reset(ip string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.attempts, ip)
}
