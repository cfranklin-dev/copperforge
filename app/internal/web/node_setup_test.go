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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/nodeagent"
	"copperforge/internal/sandbox/sandboxtest"
	"copperforge/internal/store"
)

// setupSys is a System on which every command works: the user exists after
// useradd, rootless Docker answers after its setup tool ran.
type setupSys struct {
	mu     sync.Mutex
	files  map[string]string
	cmds   []string
	user   bool
	docker bool
	// gate, when set, holds the first `apt-get update` until it is closed
	// (a long install); blocked is closed once it waits, and killed records
	// whether its context was canceled meanwhile.
	gate    chan struct{}
	blocked chan struct{}
	killed  bool
}

func (f *setupSys) Run(ctx context.Context, log io.Writer, _ []string, name string, args ...string) error {
	cmd := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	gate := f.gate
	if gate != nil && strings.HasSuffix(cmd, " update") {
		f.gate = nil
		close(f.blocked)
		f.mu.Unlock()
		<-gate
		f.mu.Lock()
		f.killed = ctx.Err() != nil
	}
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	switch {
	case name == "useradd":
		f.user = true
	case strings.Contains(cmd, "dockerd-rootless-setuptool.sh"):
		f.docker = true
	case name == "loginctl":
		f.files["/run/user/1001/bus"] = ""
	}
	_, _ = io.WriteString(log, "ran "+cmd+"\n")
	return nil
}

func (f *setupSys) Output(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case name == "id" && f.user:
		return "1001\n", nil
	case name == "runuser" && f.docker:
		return "27.3.1 [name=rootless]\n", nil
	case name == "sshd":
		return "port 22\n", nil
	case name == "ufw":
		return "Status: inactive\n", nil
	}
	return "", errors.New("no")
}

func (f *setupSys) ReadFile(p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b, ok := f.files[p]; ok {
		return []byte(b), nil
	}
	return nil, os.ErrNotExist
}

func (f *setupSys) WriteFile(p string, b []byte, _ os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = string(b)
	return nil
}

func (f *setupSys) MkdirAll(string, os.FileMode) error { return nil }
func (f *setupSys) Remove(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, p)
	return nil
}
func (f *setupSys) Exists(p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.files[p]
	return ok
}

func (f *setupSys) ran(sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

// TestNodeSetupFlow covers phase 2 end to end with the real agent and a
// fake system: approval sets the node up on connect, the Settings tab shows
// the steps and log, saving new settings sets it up again with them, and
// invalid settings are refused.
func TestNodeSetupFlow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := httptest.NewServer(e.srv.Handler())
	defer srv.Close()

	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"prod"}, "docker": {"on"}, "firewall": {"on"}, "auto_upgrades": {"on"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	dir := t.TempDir()
	sys := &setupSys{files: map[string]string{}}
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(dir, "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, Sys: sys,
		Release: func() nodeagent.OSRelease {
			return nodeagent.OSRelease{ID: "debian", VersionID: "12", VersionCodename: "bookworm", PrettyName: "Debian 12"}
		},
	}
	fp, err := agent.Enroll(context.Background(), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := e.store.ListNodes(context.Background())
	id := nodes[0].ID
	base := "/nodes/" + strconv.FormatInt(id, 10)
	if page := a.get(base + "/settings").Body.String(); !strings.Contains(page, "once the node is approved") {
		t.Fatalf("settings of a pending node:\n%s", page)
	}
	if rec := a.post(base+"/approve", url.Values{"fingerprint": {fp}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d", rec.Code)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = agent.Run(ctx) }()

	done := func() store.Node {
		var n store.Node
		waitUntil(t, "setup end", func() bool {
			n, _ = e.store.GetNode(context.Background(), id)
			return n.SetupStatus == store.NodeSetupSucceeded || n.SetupStatus == store.NodeSetupFailed
		})
		return n
	}
	n := done()
	if n.SetupStatus != store.NodeSetupSucceeded || !strings.Contains(n.SetupLog, "ran useradd") || !strings.Contains(n.SetupSteps, `"docker":{"state":"ok"`) {
		t.Fatalf("setup after approval: %s %s\n%s", n.SetupStatus, n.SetupError, n.SetupSteps)
	}
	if !sys.ran("ufw allow 22/tcp") || !sys.ran("ufw --force enable") || !sys.ran("dockerd-rootless-setuptool.sh install") {
		t.Fatalf("commands %v", sys.cmds)
	}
	page := a.get(base + "/settings").Body.String()
	for _, want := range []string{"Rootless Docker", "rootless Docker 27.3.1 is running", "ran useradd", "Re-run setup", `name="extra_ports"`} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	// Invalid settings are refused and nothing is applied.
	if rec := a.post(base+"/settings", url.Values{"name": {"web-1"}, "role": {"prod"}, "extra_ports": {"80, 99999"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid port accepted: %d", rec.Code)
	}
	// New settings: Docker and the firewall off, port 8080; set up again.
	rec = a.post(base+"/settings", url.Values{"name": {"web-a"}, "role": {"dev"}, "extra_ports": {"8080 9000"}, "auto_upgrades": {"on"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	waitUntil(t, "second setup", func() bool {
		n, _ := e.store.GetNode(context.Background(), id)
		return n.SetupStatus == store.NodeSetupSucceeded && strings.Contains(n.SetupSteps, `"docker":{"state":"skipped"`)
	})
	n, _ = e.store.GetNode(context.Background(), id)
	if n.Name != "web-a" || n.Role != store.NodeDev || n.Docker || n.Firewall || n.ExtraPorts != "8080, 9000" {
		t.Fatalf("saved settings: %+v", n)
	}
	if cfg := setupConfigOf(n); cfg.Firewall || len(cfg.ExtraPorts) != 2 || !cfg.AutoUpgrades {
		t.Fatalf("config %+v", cfg)
	}
	// Re-run.
	if rec := a.post(base+"/setup", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("re-run: %d", rec.Code)
	}
	waitUntil(t, "re-run", func() bool {
		n, _ := e.store.GetNode(context.Background(), id)
		return n.SetupStatus == store.NodeSetupSucceeded && !n.SetupWanted
	})
	if page := a.get(base + "/setup/panel").Body.String(); !strings.Contains(page, "node-setup-panel") {
		t.Fatal("panel fragment")
	}
}

// TestNodeSetupSurvivesDisconnect drops the agent's connection while apt
// runs: the command is not killed (the setup belongs to the agent
// process), the server ends the open run and starts a new one on
// reconnect, the agent queues it behind the running one, and the node ends
// up set up.
func TestNodeSetupSurvivesDisconnect(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := httptest.NewServer(e.srv.Handler())
	defer srv.Close()
	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"prod"}, "firewall": {"on"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	gate := make(chan struct{})
	sys := &setupSys{files: map[string]string{}, gate: gate, blocked: make(chan struct{})}
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(t.TempDir(), "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, Sys: sys,
		Release: func() nodeagent.OSRelease { return nodeagent.OSRelease{ID: "debian", VersionCodename: "bookworm"} },
	}
	fp, err := agent.Enroll(context.Background(), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := e.store.ListNodes(context.Background())
	id := nodes[0].ID
	_ = a.post("/nodes/"+strconv.FormatInt(id, 10)+"/approve", url.Values{"fingerprint": {fp}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _ = agent.Run(ctx) }()

	<-sys.blocked // apt-get update is running
	e.srv.nodeHub.Disconnect(id)
	waitUntil(t, "reconnect and a new setup", func() bool {
		n, _ := e.store.GetNode(context.Background(), id)
		return e.srv.nodeHub.Connected(id) && n.SetupStatus == store.NodeSetupRunning && e.srv.nodeSetupRunning(id) &&
			!strings.Contains(n.SetupLog, "ran dpkg") // the new run's log starts empty
	})
	close(gate)
	waitUntil(t, "setup end", func() bool {
		n, _ := e.store.GetNode(context.Background(), id)
		return n.SetupStatus == store.NodeSetupSucceeded && !e.srv.nodeSetupRunning(id)
	})
	if sys.killed {
		t.Fatal("apt-get was killed when the connection dropped")
	}
	n, _ := e.store.GetNode(context.Background(), id)
	if n.SetupWanted || !strings.Contains(n.SetupSteps, `"firewall":{"state":"ok"`) {
		t.Fatalf("after the queued setup: wanted=%v %s", n.SetupWanted, n.SetupSteps)
	}
}
