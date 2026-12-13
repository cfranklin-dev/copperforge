package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"

	"copperforge/internal/config"
	"copperforge/internal/store"
)

const sessionCookie = "af_session"

// session is the authenticated browser session attached to the request context.
type session struct {
	IDHash    string
	CSRFToken string
	UserID    int64  // 0 = the env-configured administrator; otherwise a user row (issue #30)
	UserName  string // the user's display name
	// Admin marks a user who is an administrator (issue #86). It is read
	// from the user row on every request, so a demotion applies at once.
	Admin bool
	// MCP names the access token of a request that came through the MCP
	// server (issue #174); "" = a browser session.
	MCP string
}

// isUser reports a portal (non-admin) session: a user who is not an
// administrator. Everything else is default deny for these (issue #30).
func (s *session) isUser() bool { return s != nil && s.UserID != 0 && !s.Admin }

// name is the display name shown to others, also for the built-in
// administrator, who has no user row.
func (s *session) name() string { return s.actor("").Name }

// submitted reports whether the session's person submitted the ticket.
func (s *session) submitted(t store.Ticket) bool {
	if s.UserID == 0 {
		return t.ByAdmin
	}
	return t.UserID == s.UserID
}

type ctxKey int

const sessionKey ctxKey = iota

func sessionFrom(ctx context.Context) *session {
	s, _ := ctx.Value(sessionKey).(*session)
	return s
}

// withSession puts the session in the request context, together with the
// actor that the request's audit events name (issue #96).
func withSession(r *http.Request, s *session) *http.Request {
	ctx := context.WithValue(r.Context(), sessionKey, s)
	return r.WithContext(store.WithActor(ctx, s.actor("")))
}

// actor is who the session acts as: the built-in administrator or a user
// (fallback names a user whose display name is not loaded yet).
func (s *session) actor(fallback string) store.Actor {
	if s.MCP != "" {
		a := (&session{UserID: s.UserID, UserName: s.UserName}).actor(fallback)
		a.Name += " via MCP (" + s.MCP + ")"
		return a
	}
	if s.UserID == 0 {
		return store.Actor{Name: store.BuiltinAdminName}
	}
	name := s.UserName
	if name == "" {
		name = fallback
	}
	if name == "" {
		name = "user #" + strconv.FormatInt(s.UserID, 10)
	}
	return store.Actor{UserID: s.UserID, Name: name}
}

// secureCookies decides the cookie Secure flag. TLS terminates at the reverse
// proxy, so "auto" follows the X-Forwarded-Proto header it sends.
func (s *Server) secureCookies(r *http.Request) bool {
	switch s.cfg.CookieSecure {
	case config.CookieSecureAlways:
		return true
	case config.CookieSecureNever:
		return false
	default:
		return isHTTPS(r)
	}
}

func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// startSession creates a session row and sets the cookie. userID 0 is the
// env-configured administrator; admin marks a user who is an administrator.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, userID int64, admin bool) (*session, error) {
	tok := randomToken(32)
	sess := store.Session{
		IDHash:    hashToken(tok),
		CSRFToken: randomToken(32),
		UserID:    userID,
		ExpiresAt: time.Now().Add(s.cfg.SessionTTL),
	}
	if err := s.store.CreateSession(r.Context(), sess); err != nil {
		return nil, err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    tok,
		Path:     "/",
		Expires:  sess.ExpiresAt,
		HttpOnly: true,
		Secure:   s.secureCookies(r),
		SameSite: http.SameSiteLaxMode,
	})
	return &session{IDHash: sess.IDHash, CSRFToken: sess.CSRFToken, UserID: userID, Admin: admin}, nil
}

// loadSession returns the session for the request cookie, or nil.
func (s *Server) loadSession(r *http.Request) (*session, error) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return nil, nil
	}
	sess, err := s.store.GetSession(r.Context(), hashToken(c.Value))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &session{IDHash: sess.IDHash, CSRFToken: sess.CSRFToken, UserID: sess.UserID}
	if out.UserID != 0 {
		u, err := s.store.GetUser(r.Context(), out.UserID)
		if errors.Is(err, store.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		out.UserName, out.Admin = u.Name(), u.Admin
	}
	return out, nil
}

func (s *Server) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode,
	})
}
