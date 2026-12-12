package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/config"
	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct-horse-battery"

func withPassword(c *config.Config) {
	c.AuthDisabled = false
	c.AdminPassword = testPassword
	c.SessionTTL = 3600e9
}

func postForm(path string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// login performs a successful login and returns the session cookie and CSRF token.
func (e *testEnv) login() (*http.Cookie, string) {
	e.t.Helper()
	rec := e.do(postForm("/login", url.Values{"password": {testPassword}}))
	if rec.Code != http.StatusSeeOther {
		e.t.Fatalf("login status %d", rec.Code)
	}
	var c *http.Cookie
	for _, ck := range rec.Result().Cookies() {
		if ck.Name == sessionCookie {
			c = ck
		}
	}
	if c == nil {
		e.t.Fatal("no session cookie")
	}
	sess, err := e.store.GetSession(e.t.Context(), hashToken(c.Value))
	if err != nil {
		e.t.Fatal(err)
	}
	return c, sess.CSRFToken
}

func TestUnauthenticatedRedirects(t *testing.T) {
	e := newTestEnv(t, withPassword)
	rec := e.get("/projects")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=%2Fprojects") {
		t.Fatalf("status %d location %q", rec.Code, rec.Header().Get("Location"))
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("HX-Request", "true")
	rec = e.do(req)
	if rec.Header().Get("HX-Redirect") != "/login" {
		t.Fatalf("htmx: expected HX-Redirect, got %v", rec.Header())
	}
	if rec := e.get("/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("healthz should be public, got %d", rec.Code)
	}
}

func TestLoginAndCSRF(t *testing.T) {
	e := newTestEnv(t, withPassword)
	if rec := e.do(postForm("/login", url.Values{"password": {"wrong-password!"}})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status %d", rec.Code)
	}
	cookie, csrf := e.login()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	if rec := e.do(req); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), csrf) {
		t.Fatalf("dashboard status %d (csrf in page: %v)", rec.Code, strings.Contains(rec.Body.String(), csrf))
	}

	// POST without a CSRF token is rejected.
	req = postForm("/logout", nil)
	req.AddCookie(cookie)
	if rec := e.do(req); rec.Code != http.StatusForbidden {
		t.Fatalf("logout without csrf status %d", rec.Code)
	}
	// Cross-site POSTs are rejected even with a token.
	req = postForm("/logout", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if rec := e.do(req); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site status %d", rec.Code)
	}
	// With the header token it succeeds and the session is destroyed.
	req = postForm("/logout", nil)
	req.AddCookie(cookie)
	req.Header.Set("X-CSRF-Token", csrf)
	if rec := e.do(req); rec.Code != http.StatusSeeOther {
		t.Fatalf("logout status %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	if rec := e.do(req); rec.Code != http.StatusSeeOther {
		t.Fatalf("after logout status %d", rec.Code)
	}
}

func TestBcryptHash(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEnv(t, func(c *config.Config) {
		c.AuthDisabled = false
		c.AdminPasswordHash = string(hash)
		c.SessionTTL = 3600e9
	})
	e.login()
}

func TestLoginThrottle(t *testing.T) {
	e := newTestEnv(t, withPassword)
	for i := 0; i < 5; i++ {
		e.do(postForm("/login", url.Values{"password": {"nope-nope-nope"}}))
	}
	rec := e.do(postForm("/login", url.Values{"password": {testPassword}}))
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected throttling, got %d", rec.Code)
	}
}

func TestAuthDisabledIssuesCSRFSession(t *testing.T) {
	e := newTestEnv(t, func(c *config.Config) { c.SessionTTL = 3600e9 })
	rec := e.get("/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if len(rec.Result().Cookies()) == 0 {
		t.Fatal("expected a session cookie carrying the CSRF token")
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                  "/",
		"/runs/3":           "/runs/3",
		"//evil.example":    "/",
		"/\\evil.example":   "/",
		"https://evil.test": "/",
		"runs":              "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
