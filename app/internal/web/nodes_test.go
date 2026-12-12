package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"copperforge/internal/nodeagent"
	"copperforge/internal/nodeproto"
	"copperforge/internal/sandbox/sandboxtest"
	"copperforge/internal/store"
)

var installTokenRe = regexp.MustCompile(`install\.sh\?t=([A-Za-z0-9_-]+)`)

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestNodeLifecycle walks a node through issue #126 end to end, with the
// real agent code against the real routes: adding it needs the runner (the
// agent is built on demand), the install command carries a single-use
// join token, the script and binary are token-gated, enrollment consumes
// the token, the admin compares the fingerprint and approves, the agent
// connects over the WebSocket and reports facts, and deleting the node
// makes the connected agent uninstall itself.
func TestNodeLifecycle(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()

	// Without the runner nothing can build the agent.
	if rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"prod"}, "docker": {"on"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "sandbox runner") {
		t.Fatalf("no runner: %d %s", rec.Code, rec.Body)
	}
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent

	if rec := a.post("/nodes", url.Values{"name": {"bad name"}, "role": {"prod"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid name accepted: %d", rec.Code)
	}
	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"prod"}, "docker": {"on"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	m := installTokenRe.FindStringSubmatch(rec.Body.String())
	if m == nil || !strings.Contains(rec.Body.String(), "| sudo sh") {
		t.Fatalf("no install command in %s", rec.Body)
	}
	token := m[1]
	nodes, _ := e.store.ListNodes(context.Background())
	if len(nodes) != 1 || nodes[0].Status != store.NodeInvited {
		t.Fatalf("nodes %+v", nodes)
	}
	id := nodes[0].ID
	if page := a.get("/nodes/" + strconv.FormatInt(id, 10)).Body.String(); strings.Contains(page, token) {
		t.Fatal("the join token is shown again after the first response")
	}

	srv := httptest.NewServer(e.srv.Handler())
	defer srv.Close()

	// The agent routes are public but token-gated.
	if resp, _ := http.Get(srv.URL + "/agent/install.sh?t=wrongwrongwrongwrongwrong"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("install.sh with a wrong token: %d", resp.StatusCode)
	}
	resp, err := http.Get(srv.URL + "/agent/install.sh?t=" + token)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("install.sh: %v %v", resp, err)
	}
	script, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(script), "TOKEN='"+token+"'") || !strings.Contains(string(script), "URL='"+srv.URL+"'") {
		t.Fatalf("script:\n%s", script)
	}
	if resp, _ := http.Get(srv.URL + "/agent/download/amd64"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("unauthenticated download: %d", resp.StatusCode)
	}
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	resp, _ = http.Get(srv.URL + "/agent/download/arm64?t=" + token)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "coppersmith-arm64-"+e.srv.nodeBuilder.Version() || len(resp.Header.Get(nodeproto.HeaderSHA256)) != 64 {
		t.Fatalf("download: %d %q", resp.StatusCode, body)
	}
	if resp.Header.Get(nodeproto.HeaderVersion) != e.srv.nodeBuilder.Version() || resp.Header.Get(nodeproto.HeaderBusy) != "" {
		t.Fatalf("download headers %v", resp.Header)
	}

	// Enroll with the real agent.
	dir := t.TempDir()
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(dir, "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), BinaryPath: filepath.Join(dir, "bin"), UnitPath: filepath.Join(dir, "unit"),
		RollbackUnitPath: filepath.Join(dir, "rollback"), Retry: 20 * time.Millisecond,
		Exec: func(context.Context, string, ...string) error { return nil },
	}
	fp, err := agent.Enroll(context.Background(), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agent.Enroll(context.Background(), srv.URL, token); err == nil {
		t.Fatal("join token reused")
	}
	if resp, _ := http.Get(srv.URL + "/agent/install.sh?t=" + token); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("install.sh after enrollment: %d", resp.StatusCode)
	}
	page := a.get("/nodes/" + strconv.FormatInt(id, 10)).Body.String()
	if !strings.Contains(page, "Approving sets the server up right away") || !strings.Contains(page, "Install Docker from Docker&#39;s repository") {
		t.Fatalf("the Approve card does not say what approval does:\n%s", page)
	}
	if !strings.Contains(page, strings.ReplaceAll(fp, "+", "&#43;")) || !strings.Contains(page, "waiting for approval") || !strings.Contains(page, "Approve") {
		t.Fatalf("pending page lacks the fingerprint %s:\n%s", fp, page)
	}

	// Pending: the agent retries without connecting until approved.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if e.srv.nodeHub.Connected(id) {
		t.Fatal("a pending node connected")
	}
	if rec := a.post("/nodes/"+strconv.FormatInt(id, 10)+"/approve", url.Values{"fingerprint": {"SHA256:someoneelse"}}); rec.Code != http.StatusConflict {
		t.Fatalf("approve with another fingerprint: %d", rec.Code)
	}
	if rec := a.post("/nodes/"+strconv.FormatInt(id, 10)+"/approve", url.Values{"fingerprint": {fp}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	waitUntil(t, "connection", func() bool { return e.srv.nodeHub.Connected(id) })
	waitUntil(t, "facts", func() bool {
		n, _ := e.store.GetNode(context.Background(), id)
		return strings.Contains(n.Facts, `"cpus"`)
	})
	page = a.get("/nodes/" + strconv.FormatInt(id, 10)).Body.String()
	if !strings.Contains(page, "connected") || !strings.Contains(page, "CPUs") {
		t.Fatalf("active page:\n%s", page)
	}
	if list := a.get("/nodes").Body.String(); !strings.Contains(list, "web-1") || !strings.Contains(list, "connected") {
		t.Fatalf("list:\n%s", list)
	}
	// `coppersmith update` (issue #145): a signed download says which
	// version Copperforge serves, and the CLI installs it and restarts.
	old := agent.Version
	agent.Version = "old"
	var restarted []string
	agent.Exec = func(_ context.Context, name string, args ...string) error {
		restarted = append(restarted, name+" "+strings.Join(args, " "))
		return nil
	}
	agent.Watch = func(context.Context, time.Time, io.Writer) error { return nil }
	var out strings.Builder
	// While a setup runs on the node, the download says busy and the
	// command refuses to restart the agent.
	waitUntil(t, "approval setup to end", func() bool { return !e.srv.nodeSetupRunning(id) })
	e.srv.setups.mu.Lock()
	if e.srv.setups.runs == nil {
		e.srv.setups.runs = map[int64]*nodeSetupRun{}
	}
	e.srv.setups.runs[id] = &nodeSetupRun{}
	e.srv.setups.mu.Unlock()
	if err := agent.UpdateNow(context.Background(), nodeagent.UpdateOptions{Out: &out}); !errors.Is(err, nodeagent.ErrBusy) || len(restarted) != 0 {
		t.Fatalf("coppersmith update during a setup: %v %q", err, restarted)
	}
	e.srv.setups.mu.Lock()
	delete(e.srv.setups.runs, id)
	e.srv.setups.mu.Unlock()
	if err := agent.UpdateNow(context.Background(), nodeagent.UpdateOptions{Out: &out}); err != nil {
		t.Fatalf("coppersmith update: %v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(agent.BinaryPath); string(b) != "coppersmith-"+runtime.GOARCH+"-"+e.srv.nodeBuilder.Version() ||
		!slices.Contains(restarted, "systemctl restart "+nodeagent.UnitName) {
		t.Fatalf("binary %q, commands %q\n%s", b, restarted, out.String())
	}
	agent.Version = old
	agent.Exec = func(context.Context, string, ...string) error { return nil }

	if rec := a.post("/nodes/"+strconv.FormatInt(id, 10)+"/join", nil); rec.Code != http.StatusConflict {
		t.Fatalf("new join token for an approved node: %d", rec.Code)
	}

	// Delete: the connected agent uninstalls itself and stops.
	if rec := a.post("/nodes/"+strconv.FormatInt(id, 10)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if err := <-done; !errors.Is(err, nodeagent.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
	if _, err := os.Stat(string(agent.Dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("agent configuration left behind")
	}
}

// TestNodeRejectAndURL covers rejecting a pending enrollment (a new
// install command; the server's key is forgotten) and the node connection
// URL setting, which the install command uses and which must be a plain
// URL because it goes into a shell script.
func TestNodeRejectAndURL(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent

	if rec := a.post("/settings/nodes", url.Values{"node_url": {"https://x.example/'; rm -rf /"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", rec.Code)
	}
	if v, _, _ := e.store.GetSetting(context.Background(), store.SettingNodeURL); v != "" {
		t.Fatalf("unsafe URL saved: %q", v)
	}
	if rec := a.post("/settings/nodes", url.Values{"node_url": {"https://vpn.example.com:8443/"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", rec.Code)
	}
	if page := a.get("/settings").Body.String(); !strings.Contains(page, "https://vpn.example.com:8443") {
		t.Fatal("settings page lacks the node URL")
	}
	rec := a.post("/nodes", url.Values{"name": {"db-1"}, "role": {"dev"}})
	if !strings.Contains(rec.Body.String(), "curl -fsSL &#39;https://vpn.example.com:8443/agent/install.sh?t=") {
		t.Fatalf("install command does not use the node URL:\n%s", rec.Body)
	}
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	n, _ := e.store.NodeByJoinToken(context.Background(), token)
	if _, err := e.store.EnrollNode(context.Background(), store.Enrollment{Token: token, PublicKey: "K", Hostname: "h", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	rec = a.post("/nodes/"+strconv.FormatInt(n.ID, 10)+"/join", nil)
	if rec.Code != http.StatusOK || installTokenRe.FindStringSubmatch(rec.Body.String()) == nil {
		t.Fatalf("reject: %d %s", rec.Code, rec.Body)
	}
	if got, _ := e.store.GetNode(context.Background(), n.ID); got.Status != store.NodeInvited || got.PublicKey != "" {
		t.Fatalf("after reject: %+v", got)
	}
}

// TestNodesAdminOnly checks that the node pages need an administrator
// while the agent routes answer without a session.
func TestNodesAdminOnly(t *testing.T) {
	e := newTestEnv(t, withPassword)
	if rec := e.get("/nodes"); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("anonymous /nodes: %d", rec.Code)
	}
	if rec := e.get("/agent/install.sh?t=abcdefghijklmnopqrstuvwxyz"); rec.Code != http.StatusForbidden {
		t.Fatalf("anonymous install.sh: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/agent/enroll", strings.NewReader(`{}`))
	if rec := e.do(req); rec.Code != http.StatusBadRequest {
		t.Fatalf("enroll without CSRF token should reach the handler: %d", rec.Code)
	}
}
