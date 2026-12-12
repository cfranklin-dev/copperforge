package web

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/config"
	"copperforge/internal/nodeagent"
	"copperforge/internal/sandbox/sandboxtest"
	"copperforge/internal/store"
)

// TestNodeDeployEndToEnd deploys through the real hub, archive endpoint and
// agent: the agent downloads the signed release (with the compose files
// compiled from the template, issue #143), unpacks it into a fresh
// ~/apps/<dir> and runs the real compose script (with a stub docker on
// PATH), and the pipeline verifies the release marker it wrote.
func TestNodeDeployEndToEnd(t *testing.T) {
	e := newTestEnv(t, withPassword, func(c *config.Config) {})
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Site", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "index.html", "<h1>hi</h1>\n")
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	node, home := e2eNode(t, e, a, "#!/bin/sh\necho \"docker $*\" >> "+dockerLog+"\nexit 0\n")

	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"},
		"prod_node": {itoa(node)}, "block_on": {"medium"}, "skip_review": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 18997, 0, false, 0))
	rec := a.post("/projects/"+itoa(pid)+"/deploy/promote", url.Values{"confirm": {"yes"}})
	id := deploymentIDFrom(rec.Header().Get("Location"))
	if id == 0 {
		t.Fatalf("promote: %q", flashOf(rec))
	}
	d := e.waitDeployment(id)
	if d.Status != store.DeploySucceeded {
		t.Fatalf("deployment: %s %s\n%s", d.Status, d.Error, d.Log)
	}
	app := filepath.Join(home, "apps", "site")
	if b, _ := os.ReadFile(filepath.Join(app, "index.html")); string(b) != "<h1>hi</h1>\n" {
		t.Fatalf("not unpacked: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(app, ".copperforge-release")); strings.TrimSpace(string(b)) != d.Commit {
		t.Fatalf("marker %q", b)
	}
	log, _ := os.ReadFile(dockerLog)
	dc := "docker compose --env-file /dev/null -p cf_site --project-directory . -f .copperforge/compose.yaml -f .copperforge/compose.prod.yaml"
	if !strings.Contains(string(log), dc+" up -d --remove-orphans") || !strings.Contains(string(log), "docker rm -f copperforge-static-site") {
		t.Fatalf("docker calls:\n%s", log)
	}
	if b, _ := os.ReadFile(filepath.Join(app, ".copperforge", "compose.prod.yaml")); !strings.Contains(string(b), `"18997:80/tcp"`) {
		t.Fatalf("compose files not in the release: %q", b)
	}
	for _, want := range []string{"Release unpacked into ~/apps/site", "Running the prod stack cf_site from the container template", "Release marker matches"} {
		if !strings.Contains(d.Log, want) {
			t.Errorf("log lacks %q:\n%s", want, d.Log)
		}
	}

	// Another program on the public port: the script stops with the
	// explanation and the agent puts the running release back.
	if _, err := exec.LookPath("ss"); err != nil {
		return // the node script checks ports with ss (iproute2); this image has none
	}
	ln, err := net.Listen("tcp", "0.0.0.0:18998")
	if err != nil {
		t.Skip("port 18998 busy")
	}
	defer ln.Close()
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 18998, 0, false, 0))
	rec = a.post("/projects/"+itoa(pid)+"/deploy/run", url.Values{"confirm": {"yes"}})
	d = e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location")))
	if d.Status != store.DeployFailed || !strings.Contains(d.Log, "Port 18998/tcp is already in use on this node") || !strings.Contains(d.Log, "previous release was put back") {
		t.Fatalf("busy port: %s %s\n%s", d.Status, d.Error, d.Log)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "index.html")); string(b) != "<h1>hi</h1>\n" {
		t.Fatalf("release lost: %q", b)
	}
}

// e2eNode enrolls, approves and connects a real agent (built by the fake
// runner) whose app commands run with their own home directory and the
// given docker stub first on PATH. It returns the node and the home.
func e2eNode(t *testing.T, e *testEnv, a *authed, docker string) (int64, string) {
	t.Helper()
	return e2eNodeWith(t, e, a, store.NodeProd, map[string]string{"docker": docker})
}

// e2eNodeWith is e2eNode with a role and stub programs by name (first on
// PATH); XDG_RUNTIME_DIR is the home directory.
func e2eNodeWith(t *testing.T, e *testEnv, a *authed, role string, stubs map[string]string) (int64, string) {
	t.Helper()
	ctx := context.Background()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := newShellServer(t, e)
	rec := a.post("/nodes", url.Values{"name": {role + "-1"}, "role": {role}, "docker": {"on"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })

	home, bin := t.TempDir(), t.TempDir()
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(t.TempDir(), "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, Sys: &setupSys{files: map[string]string{}},
		Release: func() nodeagent.OSRelease { return nodeagent.OSRelease{ID: "debian", VersionCodename: "bookworm"} },
		AppCommand: func(name string, args ...string) (*exec.Cmd, error) {
			cmd := exec.Command(name, args...)
			cmd.Env = []string{"HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin", "XDG_RUNTIME_DIR=" + home}
			return cmd, nil
		},
	}
	fp, err := agent.Enroll(ctx, srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := e.store.ListNodes(ctx)
	node := nodes[0].ID
	_ = a.post("/nodes/"+itoa(node)+"/approve", url.Values{"fingerprint": {fp}})
	actx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = agent.Run(actx) }()
	waitUntil(t, "connection", func() bool { return e.srv.nodeHub.Connected(node) })
	return node, home
}
