package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

// runScript runs a node script with sh -e in dir against fake docker and
// ss commands; the output is the script's output followed by every fake
// call (logged to a file, since some are silenced). portBusy makes the
// fake ss report a listener. COPPERFORGE_SH picks the shell (for example
// dash), default sh.
func runScript(t *testing.T, script, dir string, portBusy bool, env ...string) (string, error) {
	t.Helper()
	shell := os.Getenv("COPPERFORGE_SH")
	if shell == "" {
		shell = "sh"
	}
	sh, err := exec.LookPath(shell)
	if err != nil {
		t.Skip("no " + shell)
	}
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls.log")
	ss := "#!/bin/sh\necho \"ss $*\" >> " + calls + "\n"
	if portBusy {
		ss += "echo 'LISTEN 0 4096 0.0.0.0:80 0.0.0.0:*'\n"
	}
	for name, body := range map[string]string{
		"docker": "#!/bin/sh\necho \"docker $*\" >> " + calls + "\n[ \"$1\" = ps ] && [ -n \"$FAKE_PS\" ] && echo 0123abcd\nexit 0\n",
		"ss":     ss,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(sh, "-e", "-s")
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, env...)
	cmd.Stdin = strings.NewReader(script + "\n")
	out, err := cmd.CombinedOutput()
	logged, _ := os.ReadFile(calls)
	return string(out) + string(logged), err
}

func siteDir(t *testing.T, file string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "coolpw")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if file != "" {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// composeApp is an app directory with compiled compose files (issue
// #143) and, when file is set, that file.
func composeApp(t *testing.T, file string) string {
	t.Helper()
	dir := siteDir(t, file)
	files, err := compose.Compile(compose.FromLegacy(store.DeployContainer, 3000, 8081, 0, false, 0), "coolpw")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, compose.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range files.Map() {
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestNodeKinds checks the compose kind and the two Docker types it
// replaced deploy to nodes with the one compose script, which is valid sh
// without root steps.
func TestNodeKinds(t *testing.T) {
	for kind, want := range map[string]string{store.DeployCompose: NodeComposeCommand, store.DeployStaticDocker: NodeComposeCommand, store.DeployContainer: NodeComposeCommand,
		store.DeployStatic: "", store.DeployCustom: "", "": ""} {
		if got := NodeCommandFor(kind); got != want || NodeKind(kind) != (want != "") {
			t.Errorf("%q: wrong command", kind)
		}
	}
	for _, k := range []string{store.DeployStatic, store.DeployStaticDocker, store.DeployContainer, store.DeployCustom, store.DeployCompose} {
		if !ValidKind(k) || KindName(k) == "" {
			t.Errorf("%q: not a valid kind", k)
		}
	}
	if strings.Contains(NodeComposeCommand, "get.docker.com") || strings.Contains(NodeComposeCommand, "apt-get") || strings.Contains(NodeComposeCommand, "systemctl") {
		t.Error("a root step in the node script")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	c := exec.Command(sh, "-n")
	c.Stdin = strings.NewReader(NodeComposeCommand + "\n")
	if out, err := c.CombinedOutput(); err != nil {
		t.Errorf("sh -n: %v %s", err, out)
	}
}

// TestNodeComposeScriptRuns runs the compose script against fake docker
// and ss: the release marker, docker compose with the app's files (never
// .env for interpolation), the port pre-check (its explanation when
// another program holds a port), the old types' containers removed, and
// the failures that stop before anything changes.
func TestNodeComposeScriptRuns(t *testing.T) {
	dir := composeApp(t, "Dockerfile")
	out, err := runScript(t, NodeComposeCommand, dir, false, "COPPERFORGE_ENV=prod", "COPPERFORGE_PORTS=8081/tcp,9000/udp", "COPPERFORGE_COMMIT=abc123")
	dc := "docker compose --env-file /dev/null -p cf_coolpw --project-directory . -f .copperforge/compose.yaml -f .copperforge/compose.prod.yaml"
	if err != nil || !strings.Contains(out, dc+" config -q") || !strings.Contains(out, dc+" build") || !strings.Contains(out, dc+" up -d --remove-orphans") ||
		!strings.Contains(out, "ss -Hltn sport = :8081") || !strings.Contains(out, "ss -Hlun sport = :9000") ||
		!strings.Contains(out, "docker container inspect copperforge-coolpw") || !strings.Contains(out, "docker container inspect copperforge-static-coolpw") ||
		!strings.Contains(out, "docker image prune -f --filter label=copperforge.app=coolpw") {
		t.Fatalf("compose: err %v, output %q", err, out)
	}
	if strings.Contains(out, "volume rm") {
		t.Fatal("a volume was removed")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ReleaseFile)); string(b) != "abc123\n" {
		t.Fatalf("marker %q", b)
	}
	if i, j := strings.Index(out, " build"), strings.Index(out, " up -d"); i < 0 || j < i {
		t.Fatalf("up before build: %q", out)
	}
	out, err = runScript(t, NodeComposeCommand, composeApp(t, ""), true, "COPPERFORGE_ENV=dev", "COPPERFORGE_PORTS=80/tcp")
	if err == nil || !strings.Contains(out, "Port 80/tcp is already in use on this node") || !strings.Contains(out, "Re-run setup") || strings.Contains(out, " up -d") || strings.Contains(out, " build") {
		t.Fatalf("busy port: err %v, output %q", err, out)
	}
	// This app's own containers hold the port: they are replaced.
	out, err = runScript(t, NodeComposeCommand, composeApp(t, ""), true, "COPPERFORGE_ENV=dev", "COPPERFORGE_PORTS=80/tcp", "FAKE_PS=1")
	if err != nil || !strings.Contains(out, "docker ps -q --filter label=com.docker.compose.project=cf_coolpw --filter publish=80") || !strings.Contains(out, "compose.dev.yaml up -d") {
		t.Fatalf("own port: err %v, output %q", err, out)
	}
	if out, err := runScript(t, NodeComposeCommand, siteDir(t, "index.html"), false, "COPPERFORGE_ENV=prod"); err == nil || !strings.Contains(out, "is missing from the release") || strings.Contains(out, "config -q") || strings.Contains(out, " up -d") {
		t.Fatalf("no compose files: err %v, output %q", err, out)
	}
	if out, err := runScript(t, NodeComposeCommand, composeApp(t, ""), false, "COPPERFORGE_ENV=staging"); err == nil || !strings.Contains(out, "invalid environment") {
		t.Fatalf("bad environment: err %v, output %q", err, out)
	}
}

func TestAppStopScriptFixed(t *testing.T) {
	// Issue #162: the stop script interpolates nothing, never removes
	// anything and runs in the app's directory.
	req := AppStopExec("park-1", "shop")
	if req.Dir != "shop" || len(req.Env) != 0 || len(req.Args) != 0 || req.Script != AppStopScript {
		t.Fatalf("exec %+v", req)
	}
	for _, bad := range []string{"docker rm", "docker compose", " down", "docker volume", "prune", "sudo"} {
		if strings.Contains(AppStopScript, bad) {
			t.Errorf("the stop script contains %q", bad)
		}
	}
}

func TestAppStopScriptKeepsItStopped(t *testing.T) {
	// The stub docker prints nothing for inspect, so only the calls' order
	// is checked: the restart policy is looked at before the stop.
	out, err := runScript(t, AppStopScript, composeApp(t, ""), false, "FAKE_PS=1")
	i, j := strings.Index(out, "docker inspect"), strings.Index(out, "docker stop")
	if err != nil || i < 0 || j < i {
		t.Fatalf("stop: err %v, output %q", err, out)
	}
	if !strings.Contains(AppStopScript, "docker update --restart unless-stopped") {
		t.Error("an app with the restart policy always would start again after a reboot")
	}
}

func TestAppStartScript(t *testing.T) {
	// Issue #194: starts only the app's own stopped containers.
	req := AppStartExec("on-1", "shop")
	if req.Dir != "shop" || len(req.Env) != 0 || len(req.Args) != 0 || req.Script != AppStartScript {
		t.Fatalf("exec %+v", req)
	}
	out, err := runScript(t, AppStartScript, composeApp(t, ""), false, "FAKE_PS=1")
	if err != nil || !strings.Contains(out, "docker ps -aq --filter label=com.docker.compose.project=cf_coolpw") || !strings.Contains(out, "docker start 0123abcd") {
		t.Fatalf("start: err %v, output %q", err, out)
	}
	out, err = runScript(t, AppStartScript, composeApp(t, ""), false)
	if err == nil || !strings.Contains(out, "redeploy it") || strings.Contains(out, "docker start") {
		t.Fatalf("nothing to start: err %v, output %q", err, out)
	}
}
