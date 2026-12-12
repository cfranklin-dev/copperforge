package nodes

import (
	"archive/tar"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"copperforge/internal/nodeagent"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"

	"github.com/coder/websocket"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var testSource = fstest.MapFS{
	"go.mod":                    {Data: []byte("module copperforge\n")},
	"cmd/coppersmith/main.go":   {Data: []byte("package main\n")},
	"cmd/coppersmith/x_test.go": {Data: []byte("package main\n")},
}

func TestSourceTarDeterministic(t *testing.T) {
	a, err := SourceTar(testSource)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := SourceTar(testSource)
	if !bytes.Equal(a, b) {
		t.Fatal("source tar is not deterministic")
	}
	tr := tar.NewReader(bytes.NewReader(a))
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "cmd/coppersmith/main.go,go.mod" {
		t.Fatalf("tar entries %v (test files must be left out)", names)
	}
}

// fakeBuild returns a BuildFunc that answers with a tar of fake binaries.
func fakeBuild(calls *int, mu *sync.Mutex) BuildFunc {
	return func(ctx context.Context, src io.Reader, version string) (io.ReadCloser, error) {
		mu.Lock()
		*calls++
		mu.Unlock()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, a := range nodeproto.Arches {
			body := []byte("binary-" + a + "-" + version)
			_ = tw.WriteHeader(&tar.Header{Name: "out/" + nodeproto.BinaryName(a), Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
			_, _ = tw.Write(body)
		}
		_ = tw.Close()
		return io.NopCloser(&buf), nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBuilder(t *testing.T) {
	dir := t.TempDir()
	var calls int
	var mu sync.Mutex
	built := make(chan struct{}, 1)
	b := &Builder{Dir: dir, Source: testSource, Build: fakeBuild(&calls, &mu), Log: quiet(), OnBuilt: func() { built <- struct{}{} }}
	if st := b.Status(); st.Built || st.Building || len(st.Version) != 64 {
		t.Fatalf("initial status %+v", st)
	}
	stale := filepath.Join(dir, "oldversion")
	_ = os.MkdirAll(stale, 0o700)
	if err := b.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-built
	path, sum, ok := b.Binary("arm64")
	if !ok {
		t.Fatal("arm64 binary missing after the build")
	}
	data, _ := os.ReadFile(path)
	want := sha256.Sum256(data)
	if sum != hex.EncodeToString(want[:]) || string(data) != "binary-arm64-"+b.Version() {
		t.Fatalf("binary %q sum %s", data, sum)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old version kept")
	}
	if err := b.Ensure(context.Background()); err != nil || calls != 1 {
		t.Fatalf("built binaries rebuilt: calls=%d err=%v", calls, err)
	}
	if _, _, ok := b.Binary("386"); ok {
		t.Fatal("unsupported arch served")
	}

	// Nothing built and no runner: a clear error.
	nb := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()}
	if err := nb.Ensure(context.Background()); !errors.Is(err, ErrNoBuilder) || nb.Status().Err == "" {
		t.Fatalf("no builder: %v %+v", err, nb.Status())
	}

	// A build that produces no arm64 binary fails.
	bad := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet(), Build: func(context.Context, io.Reader, string) (io.ReadCloser, error) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_ = tw.WriteHeader(&tar.Header{Name: "out/" + nodeproto.BinaryName("amd64"), Size: 1, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("x"))
		_ = tw.Close()
		return io.NopCloser(&buf), nil
	}}
	_ = bad.Ensure(context.Background())
	waitFor(t, "failed build", func() bool { st := bad.Status(); return !st.Building && st.Err != "" })
	if st := bad.Status(); st.Built || !strings.Contains(st.Err, "arm64") {
		t.Fatalf("partial build: %+v", st)
	}
}

// fakeStore is an in-memory nodes.Store.
type fakeStore struct {
	mu    sync.Mutex
	fail  int // GetNode fails this many times first (a database problem)
	nodes map[int64]store.Node
	seen  map[int64]int
	facts map[int64]any
}

func (f *fakeStore) GetNode(_ context.Context, id int64) (store.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail > 0 {
		f.fail--
		return store.Node{}, errors.New("database is locked")
	}
	n, ok := f.nodes[id]
	if !ok {
		return n, store.ErrNotFound
	}
	return n, nil
}

func (f *fakeStore) NodeSeen(_ context.Context, id int64, _ string, facts any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen[id]++
	if facts != nil {
		f.facts[id] = facts
	}
	return nil
}

func (f *fakeStore) seenCount(id int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.seen[id]
}

type harness struct {
	st    *fakeStore
	hub   *Hub
	srv   *httptest.Server
	agent *nodeagent.Agent
}

// newHarness serves a Hub (and a signed download route like web's) and
// prepares an enrolled agent whose node has the given status.
func newHarness(t *testing.T, status string, b *Builder) *harness {
	t.Helper()
	h := &harness{st: &fakeStore{nodes: map[int64]store.Node{}, seen: map[int64]int{}, facts: map[int64]any{}}}
	h.hub = &Hub{Store: h.st, Builder: b, Log: quiet()}
	mux := http.NewServeMux()
	mux.HandleFunc(nodeproto.ConnectPath, func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		h.hub.Serve(r.Context(), ws)
	})
	mux.HandleFunc(nodeproto.DownloadPath+"{arch}", func(w http.ResponseWriter, r *http.Request) {
		path, _, ok := b.Binary(r.PathValue("arch"))
		if !ok || r.Header.Get(nodeproto.HeaderSig) == "" {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		http.ServeFile(w, r, path)
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)

	dir := t.TempDir()
	h.agent = &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(dir, "etc")), Version: "agent-old", Log: quiet(), HTTP: nodeagent.NewHTTPClient(),
		BinaryPath: filepath.Join(dir, "coppersmith"), UnitPath: filepath.Join(dir, "unit"), RollbackUnitPath: filepath.Join(dir, "rollback"),
		Retry: 20 * time.Millisecond,
		Exec:  func(context.Context, string, ...string) error { return nil },
	}
	priv, err := h.agent.Dir.Key()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.agent.Dir.SaveConfig(nodeagent.Config{URL: h.srv.URL, NodeID: 1, NodeName: "web-1"}); err != nil {
		t.Fatal(err)
	}
	h.st.nodes[1] = store.Node{ID: 1, Name: "web-1", Status: status, PublicKey: nodeproto.EncodePublicKey(priv.Public().(ed25519.PublicKey))}
	return h
}

func (h *harness) run(t *testing.T) (context.CancelFunc, chan error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	done := make(chan error, 1)
	go func() { done <- h.agent.Run(ctx) }()
	t.Cleanup(cancel)
	return cancel, done
}

func TestHubPendingThenRevoked(t *testing.T) {
	h := newHarness(t, store.NodePending, &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()})
	_, done := h.run(t)
	// The pending agent keeps retrying; each try is recorded as seen.
	waitFor(t, "retries", func() bool { return h.st.seenCount(1) >= 2 })
	if h.hub.Connected(1) {
		t.Fatal("a pending node is connected")
	}
	// Deleting the node makes the next try a revocation: the agent stops.
	h.st.mu.Lock()
	delete(h.st.nodes, 1)
	h.st.mu.Unlock()
	if err := <-done; !errors.Is(err, nodeagent.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
}

func TestHubWrongKeyRevoked(t *testing.T) {
	h := newHarness(t, store.NodeActive, &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()})
	n := h.st.nodes[1]
	n.PublicKey = nodeproto.EncodePublicKey(make([]byte, 32))
	h.st.nodes[1] = n
	_, done := h.run(t)
	if err := <-done; !errors.Is(err, nodeagent.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
}

func TestHubConnectFactsAndUninstall(t *testing.T) {
	b := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	h.agent.Version = b.Version() // up to date: no update offered
	_, done := h.run(t)
	waitFor(t, "connection", func() bool { return h.hub.Connected(1) })
	waitFor(t, "facts", func() bool {
		h.st.mu.Lock()
		defer h.st.mu.Unlock()
		f, ok := h.st.facts[1].(nodeproto.Facts)
		return ok && f.Arch == runtime.GOARCH && f.CPUs > 0
	})
	h.hub.Uninstall(context.Background(), 1)
	if err := <-done; !errors.Is(err, nodeagent.ErrRevoked) {
		t.Fatalf("Run = %v, want ErrRevoked", err)
	}
	if _, err := os.Stat(string(h.agent.Dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("uninstall left the configuration directory")
	}
	waitFor(t, "disconnect", func() bool { return !h.hub.Connected(1) })
}

func TestHubUpdatesOutdatedAgent(t *testing.T) {
	var calls int
	var mu sync.Mutex
	b := &Builder{Dir: t.TempDir(), Source: testSource, Build: fakeBuild(&calls, &mu), Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	b.OnBuilt = func() { h.hub.OfferUpdates(context.Background()) }
	_ = os.WriteFile(h.agent.BinaryPath, []byte("old"), 0o755)
	_, done := h.run(t)
	// Nothing is built yet: the connect starts a build, and the update is
	// offered when it finishes.
	if err := <-done; !errors.Is(err, nodeagent.ErrRestart) {
		t.Fatalf("Run = %v, want ErrRestart", err)
	}
	got, _ := os.ReadFile(h.agent.BinaryPath)
	if string(got) != "binary-"+runtime.GOARCH+"-"+b.Version() {
		t.Fatalf("installed binary %q", got)
	}
	if calls != 1 {
		t.Fatalf("builds = %d", calls)
	}
}

// TestHubStoreErrorRetries checks that a database error while a node
// connects makes the agent retry instead of revoking it for good.
func TestHubStoreErrorRetries(t *testing.T) {
	b := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	h.agent.Version = b.Version()
	h.st.fail = 2
	_, _ = h.run(t)
	waitFor(t, "connection after the database recovered", func() bool { return h.hub.Connected(1) })
}

func TestFactsClip(t *testing.T) {
	f := nodeproto.Facts{Hostname: strings.Repeat("h", 5000), Version: "not a version!"}.Clip()
	if len(f.Hostname) > 256 || f.Version != "" {
		t.Fatalf("clip: %d %q", len(f.Hostname), f.Version)
	}
	if nodeproto.CleanVersion(strings.Repeat("a", 64)) == "" || nodeproto.CleanVersion(strings.Repeat("a", 65)) != "" {
		t.Fatal("CleanVersion bounds")
	}
}

// TestHubNoUpdateLoop checks that an agent that comes back on its old
// version right after an update (rolled back) is not offered the same
// update again at once.
func TestHubNoUpdateLoop(t *testing.T) {
	var calls int
	var mu sync.Mutex
	b := &Builder{Dir: t.TempDir(), Source: testSource, Build: fakeBuild(&calls, &mu), Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	b.OnBuilt = func() { h.hub.OfferUpdates(context.Background()) }
	_, done := h.run(t)
	if err := <-done; !errors.Is(err, nodeagent.ErrRestart) {
		t.Fatalf("first Run = %v, want ErrRestart", err)
	}
	// systemd rolled back: the same old version connects again.
	_, done = h.run(t)
	waitFor(t, "reconnect", func() bool { return h.hub.Connected(1) })
	select {
	case err := <-done:
		t.Fatalf("the rolled-back agent was updated again: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
}

// rolledBack returns a harness whose agent was updated once and came back
// on its old version (systemd rolled it back), so the hub holds the same
// update back for an hour. busy is the hub's Busy (false for now). The
// agent is not running.
func rolledBack(t *testing.T) (*harness, *Builder, *atomic.Bool) {
	t.Helper()
	var calls int
	var mu sync.Mutex
	b := &Builder{Dir: t.TempDir(), Source: testSource, Build: fakeBuild(&calls, &mu), Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	busy := &atomic.Bool{}
	h.hub.Busy = func(int64) bool { return busy.Load() }
	b.OnBuilt = func() { h.hub.OfferUpdates(context.Background()) }
	_, done := h.run(t)
	h.restarted(t, done)
	return h, b, busy
}

// restarted waits for the agent to install an update and for the hub to
// drop its connection.
func (h *harness) restarted(t *testing.T, done chan error) {
	t.Helper()
	select {
	case err := <-done:
		if !errors.Is(err, nodeagent.ErrRestart) {
			t.Fatalf("Run = %v, want ErrRestart", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the agent was not updated")
	}
	waitFor(t, "the old connection to end", func() bool { return !h.hub.Connected(1) })
}

// stays checks that the agent keeps running on its old version.
func stays(t *testing.T, done chan error, why string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s: the agent was updated (%v)", why, err)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestHubUpdateNow covers the Update agent button (issue #131): it skips
// the hour the hub waits after a rollback, at once for a connected agent
// and on the next connect for an offline one, and leaves an up-to-date
// agent alone.
func TestHubUpdateNow(t *testing.T) {
	h, b, _ := rolledBack(t)
	ctx := context.Background()

	// Offline: the update goes out when the agent reconnects.
	if res, err := h.hub.UpdateNow(ctx, 1); res != UpdateOffline || err != nil {
		t.Fatalf("offline: %v %v", res, err)
	}
	_, done := h.run(t)
	h.restarted(t, done)

	// Rolled back again: held back, until the button is pressed.
	_, done = h.run(t)
	waitFor(t, "reconnect", func() bool { return h.hub.Connected(1) })
	stays(t, done, "without the button")
	if res, err := h.hub.UpdateNow(ctx, 1); res != UpdateSent || err != nil {
		t.Fatalf("connected: %v %v", res, err)
	}
	h.restarted(t, done)

	// Up to date: nothing is sent.
	h.agent.Version = b.Version()
	_, done = h.run(t)
	waitFor(t, "reconnect", func() bool { return h.hub.Connected(1) })
	if res, err := h.hub.UpdateNow(ctx, 1); res != UpdateCurrent || err != nil {
		t.Fatalf("current: %v %v", res, err)
	}
	stays(t, done, "up to date")
}

// TestHubUpdateNowWaitsForBusyNode checks that the button never restarts
// an agent during a setup or deployment (Busy) or an app exec, and that
// the skipped guard holds until the next offer once the node is free.
func TestHubUpdateNowWaitsForBusyNode(t *testing.T) {
	h, _, busy := rolledBack(t)
	ctx := context.Background()
	home := t.TempDir()
	h.agent.AppCommand = func(name string, args ...string) (*exec.Cmd, error) {
		cmd := exec.Command(name, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		return cmd, nil
	}

	busy.Store(true)
	_, done := h.run(t)
	waitFor(t, "reconnect", func() bool { return h.hub.Connected(1) })
	if res, err := h.hub.UpdateNow(ctx, 1); res != UpdateBusy || err != nil {
		t.Fatalf("busy: %v %v", res, err)
	}
	stays(t, done, "during a setup")
	busy.Store(false)
	h.hub.OfferUpdates(ctx) // the setup ended (endNodeSetup)
	h.restarted(t, done)

	// An app exec runs: not sent now, still forced later.
	_, done = h.run(t)
	waitFor(t, "reconnect", func() bool { return h.hub.Connected(1) })
	ectx, cancel := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = h.hub.Exec(ectx, 1, nodeproto.AppExec{ID: "exec-busy", Timeout: 30, Script: "sleep 20"}, io.Discard)
	}()
	waitFor(t, "exec running", func() bool { return h.hub.execRunning(1) })
	if res, err := h.hub.UpdateNow(ctx, 1); res != UpdateExecRunning || err != nil {
		t.Fatalf("exec running: %v %v", res, err)
	}
	stays(t, done, "during an exec")
	cancel()
	<-ended
	// The agent may still be stopping the exec and defer the first offer;
	// a deferral does not arm the guard, so a later offer goes out.
	h.offerUntilRestarted(t, done)
}

// offerUntilRestarted offers updates (as the end of a setup or deployment
// does) until the agent installs one.
func (h *harness) offerUntilRestarted(t *testing.T, done chan error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		h.hub.OfferUpdates(context.Background())
		select {
		case err := <-done:
			if !errors.Is(err, nodeagent.ErrRestart) {
				t.Fatalf("Run = %v, want ErrRestart", err)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the update was not offered again")
		}
	}
}

// TestHubUpdateNowSurvivesBuild checks that pressing the button while the
// agent's binary is still being built still skips the guard when the
// build's OnBuilt offers the update; without the button the guard holds.
func TestHubUpdateNowSurvivesBuild(t *testing.T) {
	for _, force := range []bool{true, false} {
		t.Run(map[bool]string{true: "forced", false: "control"}[force], func(t *testing.T) {
			var calls int
			var mu sync.Mutex
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			inner := fakeBuild(&calls, &mu)
			b := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet(),
				Build: func(ctx context.Context, src io.Reader, v string) (io.ReadCloser, error) {
					<-gate
					return inner(ctx, src, v)
				}}
			h := newHarness(t, store.NodeActive, b)
			b.OnBuilt = func() { h.hub.OfferUpdates(context.Background()) }
			// This version was offered moments ago and the agent came back
			// on its old one.
			h.hub.mu.Lock()
			h.hub.offers = map[int64]offer{1: {version: b.Version(), at: time.Now()}}
			h.hub.mu.Unlock()
			_, done := h.run(t)
			waitFor(t, "connection and build", func() bool { return h.hub.Connected(1) && b.Status().Building })
			if force {
				if res, err := h.hub.UpdateNow(context.Background(), 1); res != UpdateBuilding || err != nil {
					t.Fatalf("building: %v %v", res, err)
				}
			}
			release()
			waitFor(t, "build", func() bool { return b.Status().Built })
			if force {
				h.restarted(t, done)
			} else {
				stays(t, done, "after the build without the button")
			}
		})
	}
}

// TestHubDeferredUpdateOfferedAgain checks that an update the agent defers
// (a command runs that the hub does not track, as after a Copperforge
// restart) is offered again at the next offer, not an hour later: nothing
// was installed, so it is no rollback.
func TestHubDeferredUpdateOfferedAgain(t *testing.T) {
	var calls int
	var mu sync.Mutex
	built := make(chan struct{}, 1)
	b := &Builder{Dir: t.TempDir(), Source: testSource, Build: fakeBuild(&calls, &mu), Log: quiet(), OnBuilt: func() { built <- struct{}{} }}
	if err := b.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-built
	h := newHarness(t, store.NodeActive, b)
	home := t.TempDir()
	h.agent.AppCommand = func(name string, args ...string) (*exec.Cmd, error) {
		cmd := exec.Command(name, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		return cmd, nil
	}
	var busy atomic.Bool
	busy.Store(true) // no offer on connect
	h.hub.Busy = func(int64) bool { return busy.Load() }
	ev := &countEvents{}
	h.hub.Events = ev
	ctx := context.Background()
	_, done := h.run(t)
	waitFor(t, "connection", func() bool { return h.hub.Connected(1) })
	m, _ := nodeproto.NewMsg(nodeproto.TypeAppExec, nodeproto.AppExec{ID: "exec-untracked", Timeout: 30, Script: "sleep 1"})
	if err := h.hub.Send(ctx, 1, m); err != nil {
		t.Fatal(err)
	}
	busy.Store(false)
	h.hub.OfferUpdates(ctx)
	waitFor(t, "the agent to defer the update", func() bool { ev.mu.Lock(); defer ev.mu.Unlock(); return ev.updateFailed > 0 })
	h.offerUntilRestarted(t, done)
}

// countEvents is an Events that counts disconnects, failed updates and
// log lines.
type countEvents struct {
	mu           sync.Mutex
	disconnected int
	updateFailed int
	logBytes     int
}

func (c *countEvents) Connected(int64)                        {}
func (c *countEvents) Disconnected(int64)                     { c.mu.Lock(); c.disconnected++; c.mu.Unlock() }
func (c *countEvents) SetupLog(int64, nodeproto.SetupLog)     {}
func (c *countEvents) SetupStep(int64, nodeproto.SetupStep)   {}
func (c *countEvents) SetupDone(int64, nodeproto.SetupDone)   {}
func (c *countEvents) ShellOutput(int64, nodeproto.ShellData) {}
func (c *countEvents) ShellExit(int64, nodeproto.ShellExit)   {}
func (c *countEvents) UpdateFailed(int64)                     { c.mu.Lock(); c.updateFailed++; c.mu.Unlock() }
func (c *countEvents) LogLines(_ int64, l nodeproto.LogLines) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range l.Lines {
		c.logBytes += len(s)
	}
}

// TestHubLargeLogs fills five sources with long lines and asks for a
// snapshot, then streams a burst: every message must fit the hub's read
// limit, so the agent stays connected.
func TestHubLargeLogs(t *testing.T) {
	b := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	h.agent.Version = b.Version()
	ev := &countEvents{}
	h.hub.Events = ev
	long := strings.Repeat("z", 1900)
	h.agent.TailCommand = func(src nodeproto.LogSource) (*exec.Cmd, error) {
		n := "1500"
		if strings.HasSuffix(src.Target, "burst") {
			n = "3000"
		}
		return exec.Command("sh", "-c", `i=0; while [ $i -lt $1 ]; do echo "$2"; i=$((i+1)); done; sleep 60`, "sh", n, long), nil
	}
	_, _ = h.run(t)
	waitFor(t, "connection", func() bool { return h.hub.Connected(1) })
	send := func(typ string, v any) {
		m, _ := nodeproto.NewMsg(typ, v)
		if err := h.hub.Send(context.Background(), 1, m); err != nil {
			t.Fatal(err)
		}
	}
	var srcs []nodeproto.LogSource
	for i := 0; i < 5; i++ {
		srcs = append(srcs, nodeproto.LogSource{Kind: nodeproto.LogFile, Target: "/var/log/f" + strconv.Itoa(i)})
	}
	send(nodeproto.TypeLogsConfig, nodeproto.LogsConfig{Sources: srcs})
	time.Sleep(1500 * time.Millisecond) // the rings fill
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m, err := h.hub.Request(ctx, 1, nodeproto.TypeLogsSnapshot, nil)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	var snap nodeproto.LogsSnapshot
	if err := m.Decode(&snap); err != nil || len(snap.Lines) != 5 || len(snap.Lines["/var/log/f0"]) == 0 {
		t.Fatalf("snapshot: %v %d", err, len(snap.Lines))
	}
	send(nodeproto.TypeLogsWatch, nodeproto.LogsWatch{On: true})
	time.Sleep(100 * time.Millisecond)
	send(nodeproto.TypeLogsConfig, nodeproto.LogsConfig{Sources: append(srcs, nodeproto.LogSource{Kind: nodeproto.LogFile, Target: "/var/log/burst"})})
	waitFor(t, "burst streamed", func() bool { ev.mu.Lock(); defer ev.mu.Unlock(); return ev.logBytes > 400*1900 })
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if ev.disconnected != 0 || !h.hub.Connected(1) {
		t.Fatalf("the agent disconnected %d times", ev.disconnected)
	}
}

// TestHubExec runs an app exec through the hub and the real agent: output
// streams to the sink, the reply carries the exit code, and a disconnect
// ends the wait instead of hanging it.
func TestHubExec(t *testing.T) {
	b := &Builder{Dir: t.TempDir(), Source: testSource, Log: quiet()}
	h := newHarness(t, store.NodeActive, b)
	h.agent.Version = b.Version()
	home := t.TempDir()
	h.agent.AppCommand = func(name string, args ...string) (*exec.Cmd, error) {
		cmd := exec.Command(name, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		return cmd, nil
	}
	_, _ = h.run(t)
	waitFor(t, "connection", func() bool { return h.hub.Connected(1) })
	var out syncBuf
	d, err := h.hub.Exec(context.Background(), 1, nodeproto.AppExec{ID: "exec-hub-1", Timeout: 30, Script: "echo hello-$1; exit 3", Args: []string{"x"}}, &out)
	if err != nil || d.Exit != 3 || !strings.Contains(out.String(), "hello-x") {
		t.Fatalf("exec: %+v %v %q", d, err, out.String())
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.hub.Exec(context.Background(), 1, nodeproto.AppExec{ID: "exec-hub-2", Timeout: 30, Script: "sleep 20"}, &out)
		done <- err
	}()
	waitFor(t, "exec running", func() bool { return h.hub.execRunning(1) })
	h.hub.Disconnect(1)
	select {
	case err := <-done:
		if !errors.Is(err, ErrDisconnected) {
			t.Fatalf("err %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Exec hung after the disconnect")
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }
