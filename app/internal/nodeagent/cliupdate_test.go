package nodeagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"copperforge/internal/nodeproto"
)

// cliServer serves a signed download like Copperforge: 503 for the first
// `building` requests, then the binary with its version and checksum.
func cliServer(t *testing.T, a *Agent, version string, busy bool, building int32) *httptest.Server {
	t.Helper()
	bin := []byte("binary-" + version)
	sum := sha256.Sum256(bin)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		priv, _ := a.Dir.Key()
		id, _ := strconv.ParseInt(r.Header.Get(nodeproto.HeaderNode), 10, 64)
		ts, _ := strconv.ParseInt(r.Header.Get(nodeproto.HeaderTime), 10, 64)
		arch := strings.TrimPrefix(r.URL.Path, nodeproto.DownloadPath)
		if !nodeproto.Verify(priv.Public().(ed25519.PublicKey), nodeproto.DownloadMessage(id, arch, ts), r.Header.Get(nodeproto.HeaderSig)) {
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		if calls.Add(1) <= building {
			http.Error(w, "the agent is being built", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(nodeproto.HeaderSHA256, hex.EncodeToString(sum[:]))
		w.Header().Set(nodeproto.HeaderVersion, version)
		if busy {
			w.Header().Set(nodeproto.HeaderBusy, "1")
		}
		_, _ = w.Write(bin)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func cliAgent(t *testing.T) (*Agent, *[]string) {
	dir := t.TempDir()
	var cmds []string
	a := &Agent{
		Dir: Dir(filepath.Join(dir, "etc")), Version: "v1", Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: NewHTTPClient(), BinaryPath: filepath.Join(dir, "coppersmith"),
		Exec: func(_ context.Context, name string, args ...string) error {
			cmds = append(cmds, name+" "+strings.Join(args, " "))
			return nil
		},
	}
	_ = os.WriteFile(a.BinaryPath, []byte("binary-v1"), 0o755)
	return a, &cmds
}

func TestUpdateNow(t *testing.T) {
	a, cmds := cliAgent(t)
	srv := cliServer(t, a, "v2", false, 1)
	if err := a.Dir.SaveConfig(Config{URL: srv.URL, NodeID: 4}); err != nil {
		t.Fatal(err)
	}
	var watched time.Time
	a.Watch = func(_ context.Context, since time.Time, out io.Writer) error {
		watched = since
		io.WriteString(out, "  | connected to Copperforge\n")
		return nil
	}
	var out bytes.Buffer
	err := a.UpdateNow(context.Background(), UpdateOptions{Out: &out, BuildRetry: time.Millisecond})
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if b, _ := os.ReadFile(a.BinaryPath); string(b) != "binary-v2" {
		t.Fatalf("binary %q", b)
	}
	if b, _ := os.ReadFile(a.prevPath()); string(b) != "binary-v1" {
		t.Fatalf("the previous binary was not kept for the rollback: %q", b)
	}
	if strings.Join(*cmds, ";") != "systemctl restart "+UnitName || watched.IsZero() {
		t.Fatalf("commands %q, watched %v", *cmds, watched)
	}
	for _, want := range []string{"building the agent", "Copperforge serves: v2", "connected to Copperforge", "Done: the agent runs v2"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestUpdateNowCurrentBusyAndFailing(t *testing.T) {
	a, cmds := cliAgent(t)
	srv := cliServer(t, a, "v1", false, 0)
	_ = a.Dir.SaveConfig(Config{URL: srv.URL, NodeID: 4})
	a.Watch = func(context.Context, time.Time, io.Writer) error { return nil }
	var out bytes.Buffer
	if err := a.UpdateNow(context.Background(), UpdateOptions{Out: &out}); err != nil || !strings.Contains(out.String(), "Already up to date") || len(*cmds) != 0 {
		t.Fatalf("current version: %v %q\n%s", err, *cmds, out.String())
	}
	if err := a.UpdateNow(context.Background(), UpdateOptions{Out: &out, Force: true}); err != nil || len(*cmds) != 1 {
		t.Fatalf("--force on the current version: %v %q", err, *cmds)
	}

	a, cmds = cliAgent(t)
	srv = cliServer(t, a, "v2", true, 0)
	_ = a.Dir.SaveConfig(Config{URL: srv.URL, NodeID: 4})
	a.Watch = func(context.Context, time.Time, io.Writer) error { return errors.New("the service failed to start") }
	if err := a.UpdateNow(context.Background(), UpdateOptions{}); !errors.Is(err, ErrBusy) || len(*cmds) != 0 {
		t.Fatalf("busy node: %v %q", err, *cmds)
	}
	if b, _ := os.ReadFile(a.BinaryPath); string(b) != "binary-v1" {
		t.Fatal("a busy node's binary was replaced")
	}
	if err := a.UpdateNow(context.Background(), UpdateOptions{Force: true}); err == nil || !strings.Contains(err.Error(), "failed to start") {
		t.Fatalf("a failed restart must be reported: %v", err)
	}
}

func TestJournalVerdict(t *testing.T) {
	if journalVerdict([]string{"level=INFO msg=x"}) != errWatching {
		t.Fatal("no verdict yet")
	}
	if journalVerdict([]string{`level=INFO msg="connected to Copperforge" url=x`}) != nil {
		t.Fatal("connected")
	}
	if err := journalVerdict([]string{`msg="pending approval"`}); err == nil || err == errWatching {
		t.Fatal("pending")
	}
	if err := journalVerdict([]string{`msg=stopping reason="Copperforge refused this node (rejected or deleted); not reconnecting"`}); err == nil || err == errWatching {
		t.Fatal("revoked")
	}
}
