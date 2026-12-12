package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"copperforge/internal/store"
)

const flashCookie = "af_flash"

func isHTMX(r *http.Request) bool { return r.Header.Get("HX-Request") == "true" }

// isBoosted reports a full-page navigation made by hx-boost.
func isBoosted(r *http.Request) bool { return r.Header.Get("HX-Boosted") == "true" }

// wantsFragment reports whether a request should receive only a fragment
// rather than a full page (an htmx request that is not a boosted navigation).
func wantsFragment(r *http.Request) bool { return isHTMX(r) && !isBoosted(r) }

// page renders a full page using the layout.
func (s *Server) page(w http.ResponseWriter, r *http.Request, status int, tmpl, nav, title string, data any) {
	p := Page{
		Title:     title,
		Nav:       nav,
		ShowNav:   true,
		CanLogout: !s.cfg.AuthDisabled,
		Data:      data,
		Flash:     s.popFlash(w, r),
		Theme:     s.pageTheme(r.Context()),
	}
	if sess := sessionFrom(r.Context()); sess != nil {
		p.CSRF = sess.CSRFToken
		if sess.isUser() {
			p.Portal, p.UserName = true, sess.UserName
			p.CanLogout = true
		}
	}
	if p.ShowNav && !p.Portal && sessionFrom(r.Context()) != nil {
		p.Balance = s.navBalance(r.Context())
	}
	if err := s.tmpl.execute(w, status, tmpl, "layout", p); err != nil {
		s.log.Error("render page", "template", tmpl, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

// fragment renders a named template (defined inside a page file) without the layout.
func (s *Server) fragment(w http.ResponseWriter, r *http.Request, status int, tmpl, name string, data any) {
	p := Page{Data: data}
	if sess := sessionFrom(r.Context()); sess != nil {
		p.CSRF = sess.CSRFToken
	}
	if err := s.tmpl.execute(w, status, tmpl, name, p); err != nil {
		s.log.Error("render fragment", "template", tmpl, "name", name, "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

type errorPage struct{ Title, Message string }

func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int, msg string) {
	noteActError(r.Context(), msg)
	title := http.StatusText(status)
	if wantsFragment(r) {
		s.toast(w, title+": "+msg)
		w.Header().Set("HX-Reswap", "none")
		w.WriteHeader(status)
		return
	}
	s.page(w, r, status, "error", "", title, errorPage{Title: title, Message: msg})
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound, "The page you were looking for does not exist.")
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("internal error", "path", r.URL.Path, "err", err)
	s.errorPage(w, r, http.StatusInternalServerError, "Something went wrong. Check the server logs for details.")
}

// storeError maps store sentinel errors to HTTP responses.
func (s *Server) storeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.notFound(w, r)
	case errors.Is(err, store.ErrConflict):
		s.errorPage(w, r, http.StatusConflict, "An item with that name already exists.")
	case errors.Is(err, store.ErrBuiltinAgent):
		s.errorPage(w, r, http.StatusConflict, "Built-in agents cannot be deleted.")
	case errors.Is(err, store.ErrGlobalWorkflow):
		s.globalRefused(w, r)
	case errors.Is(err, store.ErrInUse):
		s.errorPage(w, r, http.StatusConflict, "This item is still referenced elsewhere and cannot be removed.")
	default:
		s.serverError(w, r, err)
	}
}

// redirect navigates the browser. htmx requests get HX-Location so the
// navigation stays an AJAX swap (and keeps history), others get a 303.
func (s *Server) redirect(w http.ResponseWriter, r *http.Request, to string) {
	if isHTMX(r) {
		w.Header().Set("HX-Location", to)
		w.WriteHeader(http.StatusOK)
		return
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// toast shows a transient notification via the HX-Trigger response header.
func (s *Server) toast(w http.ResponseWriter, msg string) {
	b, _ := json.Marshal(map[string]string{"toast": msg})
	w.Header().Set("HX-Trigger", string(b))
}

func (s *Server) setFlash(w http.ResponseWriter, r *http.Request, kind, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     flashCookie,
		Value:    url.QueryEscape(kind + "|" + msg),
		Path:     "/",
		MaxAge:   60,
		HttpOnly: true,
		Secure:   s.secureCookies(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(flashCookie)
	if err != nil {
		return nil
	}
	http.SetCookie(w, &http.Cookie{Name: flashCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: s.secureCookies(r), SameSite: http.SameSiteLaxMode})
	v, err := url.QueryUnescape(c.Value)
	if err != nil {
		return nil
	}
	kind, msg, ok := cutPipe(v)
	if !ok || msg == "" {
		return nil
	}
	switch kind {
	case "ok", "error", "warn":
	default:
		kind = "ok"
	}
	return &Flash{Kind: kind, Message: msg}
}

func cutPipe(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '|' {
			return s[:i], s[i+1:], true
		}
	}
	return "", "", false
}

// pathID parses a positive integer path value.
func pathID(r *http.Request, name string) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	return id, err == nil && id > 0
}
