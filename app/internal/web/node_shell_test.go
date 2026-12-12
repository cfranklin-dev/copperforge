package web

import (
	"context"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"copperforge/internal/config"
	"copperforge/internal/nodeagent"
	"copperforge/internal/sandbox/sandboxtest"
	"copperforge/internal/store"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var terminalWSRe = regexp.MustCompile(`data-ws="([^"]+)"`)

// shellEnv is an approved, connected node whose agent runs /bin/sh as its
// shell.
// The server has a short ReadTimeout like the real one (30 s there), so
// the tests prove the WebSockets clear their deadlines.
func shellEnv(t *testing.T, mutate ...func(*config.Config)) (*testEnv, *authed, *httptest.Server, int64) {
	t.Helper()
	e := newTestEnv(t, append([]func(*config.Config){withPassword}, mutate...)...)
	a := e.authed()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := newShellServer(t, e)
	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"dev"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(t.TempDir(), "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, Sys: &setupSys{files: map[string]string{}},
		Release:      func() nodeagent.OSRelease { return nodeagent.OSRelease{ID: "debian", VersionCodename: "bookworm"} },
		ShellCommand: func() (*exec.Cmd, error) { return exec.Command("/bin/sh"), nil },
	}
	fp, err := agent.Enroll(context.Background(), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := e.store.ListNodes(context.Background())
	id := nodes[0].ID
	_ = a.post("/nodes/"+strconv.FormatInt(id, 10)+"/approve", url.Values{"fingerprint": {fp}})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = agent.Run(ctx) }()
	waitUntil(t, "connection", func() bool { return e.srv.nodeHub.Connected(id) })
	return e, a, srv, id
}

// dialShell opens the terminal WebSocket like the browser does.
func dialShell(t *testing.T, srv *httptest.Server, a *authed, path string) (*websocket.Conn, *http.Response, error) {
	h := http.Header{}
	h.Set("Cookie", a.cookie.Name+"="+a.cookie.Value)
	h.Set("Origin", srv.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path+"&cols=80&rows=24", &websocket.DialOptions{HTTPHeader: h})
}

// readUntil reads terminal output until it contains want.
func readUntil(t *testing.T, ws *websocket.Conn, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q, got %q: %v", want, got.String(), err)
		}
		if typ == websocket.MessageBinary {
			got.Write(b)
		}
	}
	return got.String()
}

// TestNodeShell covers the terminal end to end (issue #126 phase 3): the
// password is asked again (wrong ones refused), then not within the grace
// period; the ticket is single use and bound to the session and origin;
// keystrokes reach the agent's shell and output comes back; closing
// records the session with its output and audit events.
func TestNodeShell(t *testing.T) {
	e, a, srv, id := shellEnv(t)
	base := "/nodes/" + strconv.FormatInt(id, 10)
	page := a.get(base + "/shell").Body.String()
	if !strings.Contains(page, `name="password"`) || !strings.Contains(page, "Open shell") {
		t.Fatalf("shell tab:\n%s", page)
	}
	if rec := a.post(base+"/shell", url.Values{"password": {"wrong password"}}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	rec := a.post(base+"/shell", url.Values{"password": {testPassword}})
	m := terminalWSRe.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusOK || m == nil {
		t.Fatalf("open: %d\n%s", rec.Code, rec.Body)
	}
	path := html.UnescapeString(m[1])
	for _, asset := range []string{"xterm.js?v=", "xterm-addon-webgl.js?v=", "xterm.css?v="} {
		if !strings.Contains(rec.Body.String(), asset) {
			t.Errorf("terminal lacks %s", asset)
		}
	}
	// Within the grace period no password is asked.
	if page := a.get(base + "/shell").Body.String(); strings.Contains(page, `name="password"`) {
		t.Fatal("password asked again within the grace period")
	}

	// Another origin is refused, and so is a request without the session.
	h := http.Header{"Origin": {"https://evil.example"}, "Cookie": {a.cookie.Name + "=" + a.cookie.Value}}
	if _, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h}); err == nil {
		t.Fatal("a cross-origin WebSocket was accepted")
	}
	ws, _, err := dialShell(t, srv, a, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, resp, err := dialShell(t, srv, a, path); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ticket reused: %v", err)
	}
	ctx := context.Background()
	if err := wsjson.Write(ctx, ws, browserMsg{T: "i", D: "echo hi-$((6*7))\n"}); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ws, "hi-42")
	_ = wsjson.Write(ctx, ws, browserMsg{T: "r", C: 120, R: 40})
	_ = wsjson.Write(ctx, ws, browserMsg{T: "i", D: "stty size\n"})
	readUntil(t, ws, "40 120")
	ws.Close(websocket.StatusNormalClosure, "")

	var sh store.NodeShell
	waitUntil(t, "recorded session", func() bool {
		list, _ := e.store.ListNodeShells(ctx, id)
		if len(list) == 1 && list[0].ClosedAt != nil {
			sh = list[0]
			return true
		}
		return false
	})
	if sh.Actor != store.BuiltinAdminName || sh.Reason != "closed by the user" {
		t.Fatalf("session %+v", sh)
	}
	view := a.get(base + "/shell/" + strconv.FormatInt(sh.ID, 10)).Body.String()
	if !strings.Contains(view, "hi-42") || strings.Contains(view, "\x1b") {
		t.Fatalf("transcript page:\n%s", view)
	}
	events := a.get("/activity").Body.String()
	if !strings.Contains(events, "Shell opened on node web-1") || !strings.Contains(events, "closed by the user") {
		t.Fatal("shell not in the activity log")
	}
	waitUntil(t, "shell gone", func() bool {
		e.srv.shells.mu.Lock()
		defer e.srv.shells.mu.Unlock()
		return len(e.srv.shells.conns) == 0
	})
}

// TestNodeShellIdleAndLimit closes an idle shell and refuses more than
// three at once.
func TestNodeShellIdleAndLimit(t *testing.T) {
	oldIdle, oldTick := shellIdle, shellIdleTick
	shellIdle, shellIdleTick = 300*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { shellIdle, shellIdleTick = oldIdle, oldTick })
	e, a, srv, id := shellEnv(t)
	base := "/nodes/" + strconv.FormatInt(id, 10)
	open := func() *websocket.Conn {
		rec := a.post(base+"/shell", url.Values{"password": {testPassword}})
		m := terminalWSRe.FindStringSubmatch(rec.Body.String())
		if m == nil {
			t.Fatalf("open: %d %s", rec.Code, rec.Body)
		}
		ws, _, err := dialShell(t, srv, a, html.UnescapeString(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	ws := open()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("no idle close message: %v", err)
		}
		if typ == websocket.MessageText && strings.Contains(string(b), "without input") {
			break
		}
	}
	// Keep reading so the close handshake completes, as a browser does.
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			break
		}
	}
	conns := func(n int) func() bool {
		return func() bool {
			e.srv.shells.mu.Lock()
			defer e.srv.shells.mu.Unlock()
			return len(e.srv.shells.conns) == n
		}
	}
	waitUntil(t, "idle shell gone", conns(0))
	shellIdle = time.Hour
	var open3 []*websocket.Conn
	for i := 0; i < 3; i++ {
		// The agent may still be ending the idle shell and refuse a third
		// new one until it has.
		for ws := open(); ; ws = open() {
			typ, b, err := ws.Read(ctx)
			if err == nil && typ == websocket.MessageBinary { // the prompt: it runs
				open3 = append(open3, ws)
				break
			}
			ws.CloseNow()
			if err != nil || !strings.Contains(string(b), "refused: at most") {
				t.Fatalf("shell %d: %q %v", i+1, b, err)
			}
			waitUntil(t, "refused shell gone", conns(i))
		}
	}
	if rec := a.post(base+"/shell", nil); rec.Code != http.StatusConflict {
		t.Fatalf("a fourth shell: %d", rec.Code)
	}
	for _, ws := range open3 {
		ws.CloseNow() // like a closed browser tab
	}
	waitUntil(t, "shells closed and recorded", func() bool {
		e.srv.shells.mu.Lock()
		n := len(e.srv.shells.conns)
		e.srv.shells.mu.Unlock()
		list, _ := e.store.ListNodeShells(context.Background(), id)
		closed := 0
		for _, sh := range list {
			if sh.ClosedAt != nil {
				closed++
			}
		}
		return n == 0 && closed >= 4 && closed == len(list)
	})
}

// TestNodeShellOutlivesReadTimeout keeps the agent's and the browser's
// WebSockets open past the server's ReadTimeout.
func TestNodeShellOutlivesReadTimeout(t *testing.T) {
	_, a, srv, id := shellEnv(t)
	base := "/nodes/" + strconv.FormatInt(id, 10)
	rec := a.post(base+"/shell", url.Values{"password": {testPassword}})
	ws, _, err := dialShell(t, srv, a, html.UnescapeString(terminalWSRe.FindStringSubmatch(rec.Body.String())[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	time.Sleep(time.Second) // three ReadTimeouts
	if err := wsjson.Write(context.Background(), ws, browserMsg{T: "i", D: "echo still-$((1+1))\n"}); err != nil {
		t.Fatal(err)
	}
	readUntil(t, ws, "still-2")
}

// TestNodeShellEndsWithSession closes a shell when its session logs out,
// and lets a recorded session be deleted (logged).
func TestNodeShellEndsWithSession(t *testing.T) {
	oldTick := shellIdleTick
	shellIdleTick = 50 * time.Millisecond
	t.Cleanup(func() { shellIdleTick = oldTick })
	e, a, srv, id := shellEnv(t)
	base := "/nodes/" + strconv.FormatInt(id, 10)
	rec := a.post(base+"/shell", url.Values{"password": {testPassword}})
	ws, _, err := dialShell(t, srv, a, html.UnescapeString(terminalWSRe.FindStringSubmatch(rec.Body.String())[1]))
	if err != nil {
		t.Fatal(err)
	}
	_ = a.post("/logout", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for {
		typ, b, err := ws.Read(ctx)
		if err != nil {
			t.Fatalf("no session-ended message: %v", err)
		}
		if typ == websocket.MessageText && strings.Contains(string(b), "session that opened it ended") {
			break
		}
	}
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			break
		}
	}
	var sid int64
	waitUntil(t, "recorded", func() bool {
		list, _ := e.store.ListNodeShells(context.Background(), id)
		if len(list) == 1 && list[0].ClosedAt != nil {
			sid = list[0].ID
			return true
		}
		return false
	})
	a2 := e.authed()
	if rec := a2.post(base+"/shell/"+strconv.FormatInt(sid, 10)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if list, _ := e.store.ListNodeShells(context.Background(), id); len(list) != 0 {
		t.Fatal("recorded session not deleted")
	}
	if !strings.Contains(a2.get("/activity").Body.String(), "deleted") {
		t.Fatal("deletion not logged")
	}
}

// TestNodeShellPublicOrigin accepts the origin of AGENTFLOW_BASE_URL when
// the proxy does not forward Host.
func TestNodeShellPublicOrigin(t *testing.T) {
	_, a, srv, id := shellEnv(t, func(c *config.Config) { c.BaseURL = "https://forge.example.com" })
	base := "/nodes/" + strconv.FormatInt(id, 10)
	rec := a.post(base+"/shell", url.Values{"password": {testPassword}})
	path := html.UnescapeString(terminalWSRe.FindStringSubmatch(rec.Body.String())[1])
	h := http.Header{"Origin": {"https://forge.example.com"}, "Cookie": {a.cookie.Name + "=" + a.cookie.Value}}
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+path+"&cols=80&rows=24", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("the public origin was refused: %v", err)
	}
	ws.CloseNow()
}

// newShellServer serves e with a short ReadTimeout like the real server's.
func newShellServer(t *testing.T, e *testEnv) *httptest.Server {
	srv := httptest.NewUnstartedServer(e.srv.Handler())
	srv.Config.ReadTimeout = 300 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}
