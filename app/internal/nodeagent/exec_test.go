package nodeagent

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/nodeproto"
)

func tgz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(body))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// execHarness runs app execs as the current user with HOME in a temp dir,
// downloading releases from a test server.
type execHarness struct {
	a       *Agent
	home    string
	cfg     Config
	priv    ed25519.PrivateKey
	archive []byte
	mu      sync.Mutex
	logs    strings.Builder
	done    chan nodeproto.AppExecDone
}

func newExecHarness(t *testing.T) *execHarness {
	h := &execHarness{home: t.TempDir(), done: make(chan nodeproto.AppExecDone, 4)}
	_, h.priv, _ = ed25519.GenerateKey(rand.Reader)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(nodeproto.HeaderSig) == "" || !strings.HasSuffix(r.URL.Path, "/archive") {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		_, _ = w.Write(h.archive)
	}))
	t.Cleanup(srv.Close)
	h.cfg = Config{URL: srv.URL, NodeID: 1}
	h.a = &Agent{Dir: Dir(filepath.Join(t.TempDir(), "etc")), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), HTTP: NewHTTPClient(),
		AppCommand: func(name string, args ...string) (*exec.Cmd, error) {
			cmd := exec.Command(name, args...)
			cmd.Env = []string{"HOME=" + h.home, "PATH=/usr/bin:/bin"}
			return cmd, nil
		}}
	h.a.setSend(func(typ string, v any) error {
		if l, ok := v.(nodeproto.AppExecLog); ok {
			h.mu.Lock()
			h.logs.WriteString(l.Text)
			h.mu.Unlock()
		}
		return nil
	})
	h.a.setRaw(func(m nodeproto.Msg) error {
		var d nodeproto.AppExecDone
		if m.Decode(&d) == nil {
			h.done <- d
		}
		return nil
	})
	return h
}

func (h *execHarness) run(t *testing.T, req nodeproto.AppExec) nodeproto.AppExecDone {
	t.Helper()
	h.a.startExec(h.cfg, h.priv, "msg", req)
	select {
	case d := <-h.done:
		return d
	case <-time.After(30 * time.Second):
		t.Fatal("no reply")
	}
	return nodeproto.AppExecDone{}
}

func (h *execHarness) release(t *testing.T, files map[string]string) *nodeproto.Release {
	data := tgz(t, files)
	h.mu.Lock()
	h.archive = data
	h.mu.Unlock()
	sum := sha256.Sum256(data)
	return &nodeproto.Release{DeploymentID: 7, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
}

func TestAppExecRelease(t *testing.T) {
	h := newExecHarness(t)
	outside := filepath.Join(t.TempDir(), "outside")
	_ = os.WriteFile(outside, []byte("untouched"), 0o644)

	d := h.run(t, nodeproto.AppExec{ID: "exec-0001", Dir: "web", Timeout: 30, Release: h.release(t, map[string]string{"index.html": "v1", ".copperforge-release": "c1\n"}),
		Script: "cat index.html; echo \" port=$COPPERFORGE_STATIC_PORT arg=$1\"", Args: []string{"x"}, Env: []string{"COPPERFORGE_STATIC_PORT=8081"}, Capture: true})
	if d.Exit != 0 || !strings.Contains(d.Output, "v1 port=8081 arg=x") {
		t.Fatalf("first release: %+v", d)
	}
	app := filepath.Join(h.home, "apps", "web")
	// Things a previous release (or the user) left: a symlink pointing out,
	// a server-only .env, and an .env symlink in another app.
	_ = os.Symlink(outside, filepath.Join(app, "index.html.link"))
	_ = os.WriteFile(filepath.Join(app, ".env"), []byte("SECRET=1"), 0o600)
	d = h.run(t, nodeproto.AppExec{ID: "exec-0002", Dir: "web", Timeout: 30,
		Release: h.release(t, map[string]string{"index.html": "v2", "index.html.link": "overwritten?"}), Script: "true"})
	if d.Exit != 0 {
		t.Fatalf("second release: %+v", d)
	}
	if b, _ := os.ReadFile(outside); string(b) != "untouched" {
		t.Fatal("a symlink from the previous release redirected the extraction")
	}
	if b, _ := os.ReadFile(filepath.Join(app, ".env")); string(b) != "SECRET=1" {
		t.Fatal(".env was not carried over")
	}
	if b, _ := os.ReadFile(filepath.Join(app, "index.html")); string(b) != "v2" {
		t.Fatal("not the new release")
	}
	// An .env that is a symlink is not followed.
	_ = os.Remove(filepath.Join(app, ".env"))
	_ = os.Symlink(outside, filepath.Join(app, ".env"))
	_ = h.run(t, nodeproto.AppExec{ID: "exec-0003", Dir: "web", Timeout: 30, Release: h.release(t, map[string]string{"index.html": "v3"}), Script: "true"})
	if _, err := os.Lstat(filepath.Join(app, ".env")); err == nil {
		t.Fatal("a symlinked .env was carried over")
	}

	// A failed deploy script puts the previous release back (the running
	// app keeps its files); a successful one drops it.
	d = h.run(t, nodeproto.AppExec{ID: "exec-0007", Dir: "web", Timeout: 30, Release: h.release(t, map[string]string{"index.html": "broken"}), Script: "exit 4", Capture: true})
	if d.Exit != 4 || !strings.Contains(d.Output, "previous release was put back") {
		t.Fatalf("failed deploy: %+v", d)
	}
	if b, _ := os.ReadFile(filepath.Join(app, "index.html")); string(b) != "v3" {
		t.Fatalf("after a failed deploy: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(h.home, "apps", ".web.old")); err == nil {
		t.Fatal(".web.old left after restoring")
	}
	_ = h.run(t, nodeproto.AppExec{ID: "exec-0008", Dir: "web", Timeout: 30, Release: h.release(t, map[string]string{"index.html": "v5"}), Script: "true"})
	if _, err := os.Lstat(filepath.Join(h.home, "apps", ".web.old")); err == nil {
		t.Fatal(".web.old left after a successful deploy")
	}
	// A failed first deploy has nothing to put back.
	if d := h.run(t, nodeproto.AppExec{ID: "exec-0009", Dir: "fresh", Timeout: 30, Release: h.release(t, map[string]string{"a": "b"}), Script: "false", Capture: true}); d.Exit == 0 || strings.Contains(d.Output, "put back") {
		t.Fatalf("failed first deploy: %+v", d)
	}

	// A checksum mismatch never extracts.
	rel := h.release(t, map[string]string{"index.html": "v4"})
	rel.SHA256 = strings.Repeat("0", 64)
	if d := h.run(t, nodeproto.AppExec{ID: "exec-0004", Dir: "web", Timeout: 30, Release: rel, Script: "true"}); d.Exit == 0 || !strings.Contains(d.Error, "checksum") {
		t.Fatalf("bad checksum: %+v", d)
	}
	// No app dir without a release: refused.
	if d := h.run(t, nodeproto.AppExec{ID: "exec-0005", Dir: "missing", Timeout: 30, Script: "true", Capture: true}); d.Exit == 0 {
		t.Fatalf("ran in a missing dir: %+v", d)
	}
	// Invalid requests are refused without running.
	if d := h.run(t, nodeproto.AppExec{ID: "exec-0006", Dir: "../x", Timeout: 30, Script: "true"}); d.Error == "" {
		t.Fatal("invalid request ran")
	}
}

func TestAppExecCancelAndTimeout(t *testing.T) {
	h := newExecHarness(t)
	h.a.startExec(h.cfg, h.priv, "msg", nodeproto.AppExec{ID: "exec-sleep1", Timeout: 30, Script: "echo started; sleep 30"})
	time.Sleep(300 * time.Millisecond)
	if !h.a.execsRunning() {
		t.Fatal("not running")
	}
	h.a.cancelExec("exec-sleep1")
	select {
	case d := <-h.done:
		if d.Error != "canceled" {
			t.Fatalf("%+v", d)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancel did not stop it")
	}
	if d := h.run(t, nodeproto.AppExec{ID: "exec-sleep2", Timeout: 1, Script: "sleep 30"}); d.Error != "timed out" {
		t.Fatalf("timeout: %+v", d)
	}
}

func TestAppCommandFailsClosed(t *testing.T) {
	if _, err := lookupAppUser(); err == nil {
		t.Skip("a coppersmith user exists here")
	}
	if _, err := appCommand("true"); err == nil {
		t.Fatal("a command was built without the coppersmith user")
	}
}

func TestAptSkipsInstalled(t *testing.T) {
	sys := newFakeSys()
	sys.installed = true
	st := &Setup{Sys: sys, OS: debian12, Out: newRecorder()}
	if err := st.aptInstall(context.Background(), "ufw"); err != nil || sys.ran("apt-get") {
		t.Fatalf("installed package reinstalled: %v %v", err, sys.cmds)
	}
}
