package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/config"
	"copperforge/internal/db"
	"copperforge/internal/llm/llmtest"
	"copperforge/internal/store"
)

type testEnv struct {
	t     *testing.T
	srv   *Server
	store *store.Store
	fake  *llmtest.Fake
}

func newTestEnv(t *testing.T, mutate ...func(*config.Config)) *testEnv {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	cfg := config.Config{AuthDisabled: true, CookieSecure: config.CookieSecureAuto, Workers: 1, DataDir: t.TempDir()}
	for _, m := range mutate {
		m(&cfg)
	}
	st := store.New(d)
	fake := &llmtest.Fake{}
	srv, err := New(cfg, slog.New(slog.NewTextHandler(testLogWriter(t), nil)), st, fake)
	if err != nil {
		t.Fatal(err)
	}
	// Stop background chat replies before the database closes.
	t.Cleanup(func() { srv.chatCancel(); srv.chatWG.Wait() })
	return &testEnv{t: t, srv: srv, store: st, fake: fake}
}

func (e *testEnv) do(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) get(path string) *httptest.ResponseRecorder {
	return e.do(httptest.NewRequest(http.MethodGet, path, nil))
}

func TestDashboardRendersWithAssets(t *testing.T) {
	e := newTestEnv(t)
	rec := e.get("/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{"htmx.min.js?v=", "hyperscript.min.js?v=", "app.css?v=", "Dashboard"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
		t.Errorf("unexpected CSP %q", csp)
	}
}

// TestNavGroups checks the top bar layout from issue #29: icon-only dashboard,
// settings and chat links, and the Engineer and Monitor menus marking the
// current page's group.
func TestNavGroups(t *testing.T) {
	e := newTestEnv(t)
	body := e.get("/").Body.String()
	nav := body[strings.Index(body, `<nav id="nav"`):strings.Index(body, "</nav>")]
	for _, want := range []string{
		`aria-label="Dashboard"`, `aria-label="Settings"`, `aria-label="Chat"`,
		"<summary>Engineer</summary>", "<summary>Monitor</summary>",
		`href="/agents"`, `href="/workflows"`, `href="/runs"`, `href="/activity"`, `href="/projects"`,
	} {
		if !strings.Contains(nav, want) {
			t.Errorf("nav missing %q", want)
		}
	}
	if strings.Index(nav, `aria-label="Dashboard"`) > strings.Index(nav, "Engineer") ||
		strings.Index(nav, "Monitor") > strings.Index(nav, `aria-label="Settings"`) ||
		strings.Index(nav, `aria-label="Settings"`) > strings.Index(nav, `aria-label="Chat"`) {
		t.Errorf("nav items out of order: %s", nav)
	}
	for _, text := range []string{">Dashboard<", ">Settings<", ">Chat<"} {
		if strings.Contains(nav, text) {
			t.Errorf("nav shows text %q; it should be an icon", text)
		}
	}

	for path, group := range map[string]string{"/agents": "Engineer", "/workflows": "Engineer", "/runs": "Monitor", "/activity": "Monitor"} {
		body := e.get(path).Body.String()
		if !strings.Contains(body, `class="nav-group current"`) {
			t.Errorf("%s: no current nav group", path)
			continue
		}
		i := strings.Index(body, `class="nav-group current"`)
		if !strings.Contains(body[i:i+200], "<summary>"+group+"</summary>") {
			t.Errorf("%s: current group is not %s", path, group)
		}
	}
}

func TestStaticAssetsServed(t *testing.T) {
	e := newTestEnv(t)
	rec := e.get(e.srv.tmpl.assets["js/vendor/htmx.min.js"])
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("status %d cache %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if rec := e.get("/static/js/"); rec.Code != http.StatusNotFound {
		t.Fatalf("directory listing status %d", rec.Code)
	}
}

// TestFontsServed checks issue #42: the stylesheet uses the Source font
// families with system fallbacks, and every font file it references is
// embedded and served from our own origin (the CSP allows no font CDN).
func TestFontsServed(t *testing.T) {
	e := newTestEnv(t)
	css := e.get(e.srv.tmpl.assets["css/app.css"]).Body.String()
	for _, want := range []string{`"Source Sans 3", system-ui`, `"Source Serif 4", ui-serif`, `"Source Code Pro", ui-monospace`} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing font stack %q", want)
		}
	}
	refs := regexp.MustCompile(`url\("\.\./fonts/([^"]+)"\)`).FindAllStringSubmatch(css, -1)
	if len(refs) != 12 {
		t.Fatalf("app.css references %d font files, want 12", len(refs))
	}
	for _, m := range refs {
		rec := e.get("/static/fonts/" + m[1])
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 || !strings.HasPrefix(rec.Body.String(), "wOF2") {
			t.Errorf("%s: status %d, %d bytes", m[1], rec.Code, rec.Body.Len())
		}
	}
}

func TestNotFound(t *testing.T) {
	e := newTestEnv(t)
	if rec := e.get("/does-not-exist"); rec.Code != http.StatusNotFound {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestHealth(t *testing.T) {
	e := newTestEnv(t)
	if rec := e.get("/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestFormatting(t *testing.T) {
	if got := formatInt(int64(1234567)); got != "1,234,567" {
		t.Errorf("formatInt = %q", got)
	}
	if got := formatInt(12); got != "12" {
		t.Errorf("formatInt = %q", got)
	}
}

// testLogWriter sends server logs to t.Log so failures show the cause.
// Lines logged after the test has ended (a connection still closing) are
// dropped: t.Log panics on them.
func testLogWriter(t *testing.T) io.Writer {
	w := &tWriter{t: t}
	t.Cleanup(func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.ended = true
	})
	return w
}

type tWriter struct {
	t     *testing.T
	mu    sync.Mutex
	ended bool
}

func (w *tWriter) Write(p []byte) (int, error) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return len(p), nil
	}
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func mustGet(path string) *http.Request { return httptest.NewRequest(http.MethodGet, path, nil) }

type httptestRecorder = httptest.ResponseRecorder

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

var fmtSscanf = fmt.Sscanf

func TestDashboardAndActivity(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	page := a.get("/").Body.String()
	if !strings.Contains(page, "Getting started") || !strings.Contains(page, "Awaiting approval") {
		t.Fatal("dashboard missing onboarding or stats")
	}
	_, wf := setupWorkflow(t, e, a, "full-delivery")
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", nil).Header().Get("Location"))
	e.waitRun(id, "awaiting_approval")
	page = a.get("/").Body.String()
	if !strings.Contains(page, "Waiting for you") || !strings.Contains(page, "/runs/"+itoa(id)) {
		t.Fatal("dashboard does not surface the paused run")
	}
	act := a.get("/activity?level=warn").Body.String()
	if !strings.Contains(act, "run.awaiting_approval") || strings.Contains(act, "run.created") {
		t.Fatal("activity level filter not applied")
	}
	if !strings.Contains(a.get("/activity").Body.String(), "auth.login") {
		t.Fatal("login event not logged")
	}
}

// TestPollingContainersDisinheritSwap guards issue #38: the dashboard and
// activity log poll with hx-select/hx-target on a container, and the boosted
// links inside it (body has hx-boost) would inherit them, so opening a run
// swapped in the missing #dash element of the run page and went blank.
func TestPollingContainersDisinheritSwap(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	const want = `hx-disinherit="hx-select hx-target hx-swap"`
	for _, path := range []string{"/", "/activity"} {
		body := a.get(path).Body.String()
		if !strings.Contains(body, "hx-select=") {
			t.Fatalf("%s: no polling container found", path)
		}
		if !strings.Contains(body, want) {
			t.Errorf("%s: polling container lets links inherit its swap attributes", path)
		}
	}
}

// getIfNoneMatch makes a session-less GET with an If-None-Match header.
func getIfNoneMatch(e *testEnv, path, etag string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("If-None-Match", etag)
	return e.do(req)
}
