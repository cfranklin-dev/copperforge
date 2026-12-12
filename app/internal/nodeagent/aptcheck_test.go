//go:build aptcheck

package nodeagent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"copperforge/internal/nodeproto"
)

// TestRealAptSetup runs the real package half of the setup as root on the
// system it runs on: the coppersmith user, Docker's repository with the
// embedded key, the Docker packages, and unattended upgrades. It needs
// root, apt and the network, so it is opt-in and meant for a throwaway
// container (no systemd there, so the rootless daemon, lingering and ufw
// are not covered):
//
//	CGO_ENABLED=0 go test -c -tags aptcheck -o /tmp/aptcheck.test ./internal/nodeagent
//	docker run --rm -v /tmp/aptcheck.test:/aptcheck.test:ro debian:12 /aptcheck.test -test.v
//	docker run --rm -v /tmp/aptcheck.test:/aptcheck.test:ro ubuntu:24.04 /aptcheck.test -test.v
func TestRealAptSetup(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	rel := ReadOSRelease()
	rep := &logReporter{t: t}
	st := &Setup{Sys: OS{}, OS: rel, Arch: runtime.GOARCH, Out: rep}
	if _, err := st.user(ctx); err != nil {
		t.Fatalf("user: %v", err)
	}
	if b, _ := os.ReadFile("/etc/subuid"); !strings.Contains(string(b), AppUser+":") {
		t.Fatalf("/etc/subuid: %q", b)
	}
	if err := st.installDockerPackages(ctx); err != nil {
		t.Fatalf("docker packages on %s: %v", rel.PrettyName, err)
	}
	for _, bin := range []string{"dockerd-rootless-setuptool.sh", "rootlesskit", "docker", "newuidmap"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Errorf("%s not installed: %v", bin, err)
		}
	}
	if _, err := st.upgrades(ctx, true); err != nil {
		t.Fatalf("upgrades: %v", err)
	}
	// A second run changes nothing and still works.
	if _, err := st.user(ctx); err != nil {
		t.Fatalf("user again: %v", err)
	}
	t.Logf("%s: user, Docker packages and unattended upgrades set up (%v)", rel.PrettyName, nodeproto.SetupSteps)
}

// TestRealHomeSymlinks plants symlinks in coppersmith's home pointing at
// root's files and runs the steps that touch the home again: nothing
// outside the home may change, because they run as coppersmith.
func TestRealHomeSymlinks(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	st := &Setup{Sys: OS{}, OS: ReadOSRelease(), Arch: runtime.GOARCH, Out: &logReporter{t: t}}
	if _, err := st.user(ctx); err != nil {
		t.Fatalf("user: %v", err)
	}
	secret := "/root/secret-key"
	if err := os.WriteFile(secret, []byte("SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.RemoveAll(AppHome + "/apps")
	_ = os.Remove(AppHome + "/.bashrc")
	if err := os.Symlink("/etc", AppHome+"/apps"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, AppHome+"/.bashrc"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.user(ctx); err != nil {
		t.Logf("user with a planted ~/apps symlink: %v", err)
	}
	if err := st.ensureBashrc(ctx); err == nil {
		t.Log("ensureBashrc succeeded through the symlink?")
	}
	for _, p := range []string{"/etc", secret} {
		var fi os.FileInfo
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if uid := fi.Sys().(*syscall.Stat_t).Uid; uid != 0 {
			t.Errorf("%s is now owned by uid %d", p, uid)
		}
	}
	if b, _ := os.ReadFile(secret); string(b) != "SECRET\n" {
		t.Errorf("the root file behind ~/.bashrc changed: %q", b)
	}
}

// TestRealShellIdentity opens the real coppersmith shell and checks that
// it runs as coppersmith with none of root's groups.
func TestRealShellIdentity(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	st := &Setup{Sys: OS{}, OS: ReadOSRelease(), Arch: runtime.GOARCH, Out: &logReporter{t: t}}
	if _, err := st.user(context.Background()); err != nil {
		t.Fatalf("user: %v", err)
	}
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var out strings.Builder
	var mu sync.Mutex
	exited := make(chan string, 1)
	send := func(typ string, v any) error {
		mu.Lock()
		defer mu.Unlock()
		switch m := v.(type) {
		case nodeproto.ShellData:
			out.Write(m.Data)
		case nodeproto.ShellExit:
			exited <- m.Reason
		}
		return nil
	}
	var sh shells
	a.openShell(&sh, nodeproto.ShellOpen{ID: "real-shell", Cols: 80, Rows: 24}, send)
	sh.input(nodeproto.ShellData{ID: "real-shell", Data: []byte("echo WHO=$(id -un) GROUPS=$(id -G) HOME=$HOME; exit\n")})
	select {
	case r := <-exited:
		t.Logf("exit: %s", r)
	case <-time.After(10 * time.Second):
		t.Fatal("the shell did not exit")
	}
	mu.Lock()
	text := out.String()
	mu.Unlock()
	m := regexp.MustCompile(`WHO=(\S+) GROUPS=([0-9 ]+) HOME=(\S+)`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no identity line in %q", text)
	}
	if m[1] != AppUser || m[3] != AppHome {
		t.Errorf("shell runs as %q with HOME %q", m[1], m[3])
	}
	for _, g := range strings.Fields(m[2]) {
		if g == "0" {
			t.Errorf("the shell has root's group: %s", m[2])
		}
	}
	t.Logf("shell identity: %s", m[0])
}

type logReporter struct{ t *testing.T }

func (r *logReporter) Write(p []byte) (int, error) { return len(p), nil }
func (r *logReporter) Step(step, state, detail string) {
	r.t.Logf("step %s: %s %s", step, state, detail)
}

// TestRealLogAccess tails as coppersmith: a log of the adm group is
// readable (after the setup added the group), a root-only file is not.
func TestRealLogAccess(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	ctx := context.Background()
	st := &Setup{Sys: OS{}, OS: ReadOSRelease(), Arch: runtime.GOARCH, Out: &logReporter{t: t}}
	if _, err := st.user(ctx); err != nil {
		t.Fatalf("user: %v", err)
	}
	if err := st.aptInstall(ctx, "less"); err != nil { // writes /var/log/apt/term.log (root:adm 0640)
		t.Fatalf("apt: %v", err)
	}
	read := func(p string) (string, error) {
		cmd, err := tailCommand(nodeproto.LogSource{Kind: nodeproto.LogFile, Target: p})
		if err != nil {
			return "", err
		}
		cmd.Args = []string{"tail", "-n", "3", "--", p} // no -F: return at once
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	if out, err := read("/var/log/apt/term.log"); err != nil || out == "" {
		t.Errorf("an adm log is not readable as coppersmith: %v %q", err, out)
	}
	if out, err := read("/etc/shadow"); err == nil {
		t.Errorf("/etc/shadow is readable as coppersmith: %q", out)
	}
}

// TestRealInventory runs the real inventory (no systemd or ss in a bare
// container, so services and listeners may be empty; log files are not).
func TestRealInventory(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	st := &Setup{Sys: OS{}, OS: ReadOSRelease(), Arch: runtime.GOARCH, Out: &logReporter{t: t}}
	if _, err := st.user(context.Background()); err != nil {
		t.Fatalf("user: %v", err)
	}
	inv := CollectInventory(context.Background())
	if len(inv.LogFiles) == 0 {
		t.Fatalf("no log files: %+v", inv)
	}
	for _, f := range inv.LogFiles {
		if !isCurrentLog(f) {
			t.Errorf("rotated file listed: %s", f)
		}
	}
	t.Logf("inventory: %d services, %d containers, %d listeners, files %v", len(inv.Services), len(inv.Containers), len(inv.Listening), inv.LogFiles)
}

// TestRealAppExec runs an app exec through the production path (appCommand,
// as coppersmith) with a hostile archive: entries with ../ and absolute
// paths must not land outside ~/apps, and the script runs as coppersmith.
func TestRealAppExec(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	st := &Setup{Sys: OS{}, OS: ReadOSRelease(), Arch: runtime.GOARCH, Out: &logReporter{t: t}}
	if _, err := st.user(context.Background()); err != nil {
		t.Fatalf("user: %v", err)
	}
	h := newExecHarness(t)
	h.a.AppCommand = nil // the real, fail-closed path
	h.a.Dir = Dir(t.TempDir())
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"index.html", "../escaped.txt", "/tmp/absolute.txt", "sub/../../escaped2.txt"} {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x\n"))
	}
	_ = tw.Close()
	_ = gz.Close()
	data := buf.Bytes()
	h.mu.Lock()
	h.archive = data
	h.mu.Unlock()
	sum := sha256.Sum256(data)
	d := h.run(t, nodeproto.AppExec{ID: "exec-real-1", Dir: "web", Timeout: 60, Capture: true,
		Release: &nodeproto.Release{DeploymentID: 1, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))},
		Script:  "echo ran"})
	t.Logf("hostile archive: exit=%d err=%q", d.Exit, d.Error)
	if d.Exit == 0 || strings.Contains(d.Output, "ran") {
		t.Errorf("a hostile archive was deployed: %+v", d)
	}
	for _, p := range []string{AppHome + "/escaped.txt", AppHome + "/apps/escaped.txt", "/tmp/absolute.txt", AppHome + "/escaped2.txt"} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("the archive wrote %s", p)
		}
	}
	// A clean release runs its script as coppersmith in ~/apps/web.
	d = h.run(t, nodeproto.AppExec{ID: "exec-real-2", Dir: "web", Timeout: 60, Capture: true,
		Release: h.release(t, map[string]string{"index.html": "ok"}),
		Script:  "echo WHO=$(id -un) UID=$(id -u) PWD=$PWD"})
	t.Logf("clean release: exit=%d err=%q out=%q", d.Exit, d.Error, d.Output)
	if d.Exit != 0 || !strings.Contains(d.Output, "WHO=coppersmith") || strings.Contains(d.Output, "UID=0 ") ||
		!strings.Contains(d.Output, "PWD="+AppHome+"/apps/web") {
		t.Errorf("not run as coppersmith in ~/apps/web: %+v", d)
	}
}
