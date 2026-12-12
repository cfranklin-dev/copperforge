package nodeagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/nodeproto"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Errors that end Run.
var (
	// ErrRevoked: Copperforge does not know this node (rejected, deleted
	// or never enrolled); the agent stops and systemd leaves it stopped.
	ErrRevoked = errors.New("Copperforge refused this node (rejected or deleted); not reconnecting")
	// ErrRestart: a new binary is installed; exit so systemd restarts it.
	ErrRestart = errors.New("updated; restarting")
)

var errPending = errors.New("waiting for an administrator to approve this node in Copperforge")

// Timings.
const (
	RetryInterval = 15 * time.Second
	FactsInterval = 5 * time.Minute
	maxBinary     = 64 << 20
	maxMessage    = 1 << 20
)

// Agent is a node agent.
type Agent struct {
	Dir     Dir
	Version string // the build version (source hash), set by -ldflags
	Log     *slog.Logger
	// HTTP is the client for enrollment and downloads; it must not follow
	// redirects (NewHTTPClient).
	HTTP *http.Client
	// Exec runs a system command (systemctl during uninstall); tests
	// replace it.
	Exec func(ctx context.Context, name string, args ...string) error
	// Paths of the installed agent; tests point them elsewhere.
	BinaryPath, UnitPath, RollbackUnitPath string
	// Smoke checks a downloaded binary before it is installed (runs its
	// version command); nil skips the check (tests with fake binaries).
	Smoke func(ctx context.Context, path, version string) error
	// Retry is the reconnect delay (RetryInterval when zero).
	Retry time.Duration
	// Sys is what server setup acts on (OS in production); nil refuses
	// setup requests.
	Sys System
	// Release describes the system (ReadOSRelease when nil).
	Release func() OSRelease
	// ShellCommand builds a shell's command (the coppersmith login shell
	// when nil); tests use /bin/sh.
	ShellCommand func() (*exec.Cmd, error)
	// TailCommand builds a log tail's command (tailCommand, as
	// coppersmith, when nil); tests run tail directly.
	TailCommand func(nodeproto.LogSource) (*exec.Cmd, error)
	// Inventory lists what could be monitored (CollectInventory when nil).
	Inventory func(context.Context) nodeproto.Inventory
	// Watch follows the service after `coppersmith update` restarts it
	// (watchJournal when nil); tests replace it.
	Watch WatchFunc

	logs *logManager // monitored logs; belongs to the process
	// AppCommand builds a command run as coppersmith (appCommand, which
	// fails closed, when nil); tests run as the current user.
	AppCommand func(name string, args ...string) (*exec.Cmd, error)
	execs      execs
	rawFn      func(nodeproto.Msg) error // the current connection's raw sender

	// The setup belongs to the process, not the connection: a dropped
	// WebSocket must never kill apt halfway (setupCtx is Run's context).
	setupCtx  context.Context
	setupMu   sync.Mutex
	setupOn   bool
	setupNext *nodeproto.SetupRequest // the latest request that came in while one ran
	sendFn    func(string, any) error // the current connection's sender; nil while disconnected
}

// SetupTimeout bounds one setup.
const SetupTimeout = 45 * time.Minute

// sendCurrent sends on the current connection; messages are dropped while
// the agent is disconnected.
func (a *Agent) sendCurrent(typ string, v any) error {
	a.setupMu.Lock()
	send := a.sendFn
	a.setupMu.Unlock()
	if send == nil {
		return errors.New("not connected")
	}
	return send(typ, v)
}

func (a *Agent) setSend(fn func(string, any) error) {
	a.setupMu.Lock()
	a.sendFn = fn
	a.setupMu.Unlock()
}

func (a *Agent) setRaw(fn func(nodeproto.Msg) error) {
	a.setupMu.Lock()
	a.rawFn = fn
	a.setupMu.Unlock()
}

// sendCurrentMsg sends a prepared message (a reply) on the current
// connection.
func (a *Agent) sendCurrentMsg(m nodeproto.Msg) error {
	a.setupMu.Lock()
	raw := a.rawFn
	a.setupMu.Unlock()
	if raw == nil {
		return errors.New("not connected")
	}
	return raw(m)
}

func (a *Agent) setupRunning() bool {
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	return a.setupOn
}

// New returns an agent with the production paths.
func New(version string, log *slog.Logger) *Agent {
	return &Agent{
		Dir: Dir(ConfigDir), Version: version, Log: log, HTTP: NewHTTPClient(),
		Exec: runCommand, Smoke: smokeTest, Sys: OS{},
		BinaryPath: BinaryPath, UnitPath: UnitPath, RollbackUnitPath: RollbackUnitPath,
	}
}

// NewHTTPClient is an HTTP client that never follows redirects, so the
// node only ever talks to the URL it enrolled with.
func NewHTTPClient() *http.Client {
	return &http.Client{
		Timeout:       5 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func runCommand(ctx context.Context, name string, args ...string) error {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, bytes.TrimSpace(out))
	}
	return nil
}

// Enroll registers this server with Copperforge using a join token and
// saves the configuration. It returns the key fingerprint the
// administrator compares before approving.
func (a *Agent) Enroll(ctx context.Context, baseURL, token string) (string, error) {
	baseURL = strings.TrimRight(baseURL, "/")
	if err := ValidURL(baseURL); err != nil {
		return "", err
	}
	priv, err := a.Dir.Key()
	if err != nil {
		return "", err
	}
	pub := priv.Public().(ed25519.PublicKey)
	f := CollectFacts(a.Version)
	host := f.Hostname
	if host == "" {
		host = "unknown"
	}
	req := nodeproto.EnrollRequest{
		Token: token, PublicKey: nodeproto.EncodePublicKey(pub), Hostname: host,
		OSID: f.OSID, OSVersion: f.OSVersion, Arch: runtime.GOARCH,
	}
	if err := req.Validate(); err != nil {
		return "", err
	}
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+nodeproto.EnrollPath, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	hr.Header.Set("Content-Type", "application/json")
	resp, err := a.HTTP.Do(hr)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxMessage))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("enrollment refused (%s): %s", resp.Status, strings.TrimSpace(string(raw)))
	}
	var out nodeproto.EnrollResponse
	if err := json.Unmarshal(raw, &out); err != nil || out.NodeID <= 0 {
		return "", fmt.Errorf("unexpected enrollment reply: %s", raw)
	}
	if err := a.Dir.SaveConfig(Config{URL: baseURL, NodeID: out.NodeID, NodeName: out.NodeName}); err != nil {
		return "", err
	}
	return nodeproto.Fingerprint(pub), nil
}

// Run connects to Copperforge and serves until ctx ends, the node is
// revoked (ErrRevoked) or an update was installed (ErrRestart). It
// reconnects after failures and while the node waits for approval.
func (a *Agent) Run(ctx context.Context) error {
	cfg, err := a.Dir.LoadConfig()
	if err != nil {
		return err
	}
	priv, err := a.Dir.Key()
	if err != nil {
		return err
	}
	a.setupCtx = ctx
	a.logs = newLogManager(a)
	go a.logs.run(ctx)
	if a.Exec != nil {
		// An updated agent brings its units up to date.
		if _, err := a.EnsureUnits(ctx); err != nil {
			a.Log.Warn("update the systemd units", "err", err)
		}
	}
	retry := a.Retry
	if retry <= 0 {
		retry = RetryInterval
	}
	for {
		err := a.session(ctx, cfg, priv)
		switch {
		case errors.Is(err, ErrRevoked), errors.Is(err, ErrRestart):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errPending):
			a.Log.Info("pending approval", "node", cfg.NodeName)
		case err != nil:
			a.Log.Warn("connection to Copperforge failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retry):
		}
	}
}

func wsURL(base string) string {
	if strings.HasPrefix(base, "https://") {
		return "wss://" + strings.TrimPrefix(base, "https://") + nodeproto.ConnectPath
	}
	return "ws://" + strings.TrimPrefix(base, "http://") + nodeproto.ConnectPath
}

// session is one WebSocket connection.
func (a *Agent) session(ctx context.Context, cfg Config, priv ed25519.PrivateKey) error {
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	c, _, err := websocket.Dial(dctx, wsURL(cfg.URL), &websocket.DialOptions{HTTPClient: a.HTTP})
	cancel()
	if err != nil {
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(maxMessage)

	var m nodeproto.Msg
	if err := wsjson.Read(ctx, c, &m); err != nil {
		return err
	}
	var ch nodeproto.Challenge
	if m.Type != nodeproto.TypeChallenge || m.Decode(&ch) != nil || ch.Nonce == "" {
		return fmt.Errorf("unexpected first message %q", m.Type)
	}
	hello, _ := nodeproto.NewMsg(nodeproto.TypeHello, nodeproto.Hello{
		NodeID: cfg.NodeID, Signature: nodeproto.Sign(priv, nodeproto.AuthMessage(cfg.NodeID, ch.Nonce)),
		Version: a.Version, Arch: runtime.GOARCH,
	})
	if err := wsjson.Write(ctx, c, hello); err != nil {
		return err
	}
	if err := wsjson.Read(ctx, c, &m); err != nil {
		return err
	}
	switch m.Type {
	case nodeproto.TypeWelcome:
	case nodeproto.TypePending:
		return errPending
	case nodeproto.TypeRevoked:
		return ErrRevoked
	default:
		var e nodeproto.Error
		_ = m.Decode(&e)
		return fmt.Errorf("refused (%s): %s", m.Type, e.Message)
	}
	a.Log.Info("connected to Copperforge", "url", cfg.URL, "node", cfg.NodeName)
	a.forgetPrevious() // this binary works: no rollback needed any more

	sctx, stop := context.WithCancel(ctx)
	defer stop()
	send := func(typ string, v any) error {
		msg, err := nodeproto.NewMsg(typ, v)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(sctx, 30*time.Second)
		defer cancel()
		return wsjson.Write(wctx, c, msg)
	}
	a.setSend(send)
	defer a.setSend(nil)
	a.setRaw(func(m nodeproto.Msg) error { return a.sendMsg(sctx, c, m) })
	defer a.setRaw(nil)
	defer a.logs.setWatch(false) // Copperforge says again on the next connection
	var sh shells
	defer sh.closeAll() // shells belong to the connection
	go func() {
		t := time.NewTicker(FactsInterval)
		defer t.Stop()
		for {
			if err := send(nodeproto.TypeFacts, CollectFacts(a.Version)); err != nil {
				stop()
				return
			}
			select {
			case <-sctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	for {
		var m nodeproto.Msg
		if err := wsjson.Read(sctx, c, &m); err != nil {
			return err
		}
		switch m.Type {
		case nodeproto.TypeFacts:
			if err := send(nodeproto.TypeFacts, CollectFacts(a.Version)); err != nil {
				return err
			}
		case nodeproto.TypeUpdate:
			var u nodeproto.Update
			if err := m.Decode(&u); err != nil {
				return err
			}
			if a.setupRunning() || a.execsRunning() {
				// Never restart in the middle of a setup; Copperforge
				// offers the update again when it ends.
				_ = send(nodeproto.TypeError, nodeproto.Error{Message: "update deferred: a setup or deployment is running"})
				continue
			}
			if err := a.update(ctx, cfg, priv, u); err != nil {
				a.Log.Error("update failed", "err", err)
				_ = send(nodeproto.TypeError, nodeproto.Error{Message: "update failed: " + err.Error()})
				continue
			}
			c.Close(websocket.StatusNormalClosure, "updating")
			return ErrRestart
		case nodeproto.TypeSetup:
			var req nodeproto.SetupRequest
			if err := m.Decode(&req); err != nil {
				return err
			}
			a.startSetup(req)
		case nodeproto.TypeShellOpen:
			var o nodeproto.ShellOpen
			if m.Decode(&o) == nil {
				a.openShell(&sh, o, send)
			}
		case nodeproto.TypeShellInput:
			var d nodeproto.ShellData
			if m.Decode(&d) == nil {
				sh.input(d)
			}
		case nodeproto.TypeShellResize:
			var r nodeproto.ShellResize
			if m.Decode(&r) == nil {
				sh.resize(r)
			}
		case nodeproto.TypeShellClose:
			var c nodeproto.ShellClose
			if m.Decode(&c) == nil {
				sh.close(c.ID)
			}
		case nodeproto.TypeLogsConfig:
			var c nodeproto.LogsConfig
			if m.Decode(&c) == nil {
				a.logs.configure(ctx, c.Sources)
			}
		case nodeproto.TypeLogsWatch:
			var w nodeproto.LogsWatch
			if m.Decode(&w) == nil {
				a.logs.setWatch(w.On)
			}
		case nodeproto.TypeLogsSnapshot:
			reply, _ := nodeproto.NewMsg(nodeproto.TypeLogsSnapshotOK, a.logs.snapshot())
			reply.ID = m.ID
			_ = a.sendMsg(sctx, c, reply)
		case nodeproto.TypeInventory:
			id := m.ID
			go func() {
				inv := a.Inventory
				if inv == nil {
					inv = CollectInventory
				}
				ictx, cancel := context.WithTimeout(sctx, 30*time.Second)
				defer cancel()
				reply, _ := nodeproto.NewMsg(nodeproto.TypeInventoryOK, inv(ictx).Clip())
				reply.ID = id
				_ = a.sendMsg(sctx, c, reply)
			}()
		case nodeproto.TypeAppExec:
			var req nodeproto.AppExec
			if m.Decode(&req) == nil {
				a.startExec(cfg, priv, m.ID, req)
			}
		case nodeproto.TypeAppExecCancel:
			var c nodeproto.AppExecCancel
			if m.Decode(&c) == nil {
				a.cancelExec(c.ID)
			}
		case nodeproto.TypeFirewall:
			var fc nodeproto.SetupConfig
			id := m.ID
			if m.Decode(&fc) == nil {
				go func() {
					reply, _ := nodeproto.NewMsg(nodeproto.TypeFirewallDone, a.runFirewall(sctx, fc))
					reply.ID = id
					_ = a.sendMsg(sctx, c, reply)
				}()
			}
		case nodeproto.TypeUninstall:
			c.Close(websocket.StatusNormalClosure, "uninstalling")
			if err := a.Uninstall(ctx, false); err != nil {
				a.Log.Error("uninstall", "err", err)
			}
			return ErrRevoked
		case nodeproto.TypeRevoked:
			return ErrRevoked
		}
	}
}

// update downloads the binary for this architecture with a signed
// request, checks its SHA-256 and replaces the running binary.
func (a *Agent) update(ctx context.Context, cfg Config, priv ed25519.PrivateKey, u nodeproto.Update) error {
	want, err := hex.DecodeString(u.SHA256)
	if err != nil || len(want) != sha256.Size {
		return errors.New("invalid checksum in the update message")
	}
	resp, err := a.signedDownload(ctx, cfg, priv)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download: %s", resp.Status)
	}
	return a.installUpdate(ctx, io.LimitReader(resp.Body, maxBinary), want, u.Version)
}

// signedDownload requests the binary for this architecture, signed with
// the node's key. The caller checks the status and closes the body.
func (a *Agent) signedDownload(ctx context.Context, cfg Config, priv ed25519.PrivateKey) (*http.Response, error) {
	arch := runtime.GOARCH
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.URL+nodeproto.DownloadPath+arch, nil)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	req.Header.Set(nodeproto.HeaderNode, strconv.FormatInt(cfg.NodeID, 10))
	req.Header.Set(nodeproto.HeaderTime, strconv.FormatInt(now, 10))
	req.Header.Set(nodeproto.HeaderSig, nodeproto.Sign(priv, nodeproto.DownloadMessage(cfg.NodeID, arch, now)))
	return a.HTTP.Do(req)
}

func (a *Agent) binaryPath() string { return a.BinaryPath }

// Uninstall removes the agent: its configuration and key, the binary and
// the systemd unit. The coppersmith user, Docker and deployed apps stay.
// stopService also stops the running service; the command line passes
// true, while the agent removing itself (the node was deleted) passes
// false and then exits, which ends the service (Restart=on-failure does
// not restart a clean exit).
func (a *Agent) Uninstall(ctx context.Context, stopService bool) error {
	var errs []error
	if a.Exec != nil {
		args := []string{"disable", UnitName}
		if stopService {
			args = []string{"disable", "--now", UnitName}
		}
		if err := a.Exec(ctx, "systemctl", args...); err != nil {
			errs = append(errs, err)
		}
	}
	for _, p := range []string{string(a.Dir), a.binaryPath(), a.prevPath(), a.unitPath(), a.rollbackPath()} {
		if p == "" || p == "/" || !filepath.IsAbs(p) {
			continue
		}
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
		}
	}
	if a.Exec != nil {
		if err := a.Exec(ctx, "systemctl", "daemon-reload"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func newSHA256() hash.Hash { return sha256.New() }

// sendMsg writes a prepared message (a reply carrying its request's ID).
func (a *Agent) sendMsg(ctx context.Context, c *websocket.Conn, m nodeproto.Msg) error {
	wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return wsjson.Write(wctx, c, m)
}

// setupReporter sends a setup's progress to Copperforge over whatever
// connection is current. Output is buffered and sent at most every 300 ms
// or 8 KiB.
type setupReporter struct {
	id   string
	send func(string, any) error
	mu   sync.Mutex
	buf  []byte
	last time.Time
}

func (r *setupReporter) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.buf = append(r.buf, p...)
	flush := len(r.buf) >= 8<<10 || time.Since(r.last) > 300*time.Millisecond
	r.mu.Unlock()
	if flush {
		r.flush()
	}
	return len(p), nil
}

func (r *setupReporter) flush() {
	r.mu.Lock()
	text := strings.ToValidUTF8(string(r.buf), "?")
	r.buf, r.last = nil, time.Now()
	r.mu.Unlock()
	if text != "" {
		_ = r.send(nodeproto.TypeSetupLog, nodeproto.SetupLog{ID: r.id, Text: text})
	}
}

func (r *setupReporter) Step(step, state, detail string) {
	r.flush()
	_ = r.send(nodeproto.TypeSetupStep, nodeproto.SetupStep{ID: r.id, Step: step, State: state, Detail: detail})
}

// startSetup runs a setup in the background. Setups run one at a time;
// a request that arrives while one runs is queued (the latest wins) and
// runs next, so Copperforge always ends up with its newest settings
// applied.
func (a *Agent) startSetup(req nodeproto.SetupRequest) {
	if a.Sys == nil {
		_ = a.sendCurrent(nodeproto.TypeSetupDone, nodeproto.SetupDone{ID: req.ID, Error: "this agent cannot set up the server"})
		return
	}
	a.setupMu.Lock()
	if a.setupOn {
		a.setupNext = &req
		a.setupMu.Unlock()
		return
	}
	a.setupOn = true
	a.setupMu.Unlock()
	go func() {
		for {
			a.runSetup(req)
			a.setupMu.Lock()
			next := a.setupNext
			a.setupNext = nil
			if next == nil {
				a.setupOn = false
				a.setupMu.Unlock()
				return
			}
			a.setupMu.Unlock()
			req = *next
		}
	}()
}

func (a *Agent) runSetup(req nodeproto.SetupRequest) {
	base := a.setupCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, SetupTimeout)
	defer cancel()
	rep := &setupReporter{id: req.ID, send: a.sendCurrent}
	release := a.Release
	if release == nil {
		release = ReadOSRelease
	}
	st := &Setup{Sys: a.Sys, OS: release(), Arch: runtime.GOARCH, Out: rep, WaitBus: 30 * time.Second}
	err := st.Run(ctx, req.Config)
	rep.flush()
	d := nodeproto.SetupDone{ID: req.ID, OK: err == nil}
	if err != nil {
		d.Error = err.Error()
	}
	_ = a.sendCurrent(nodeproto.TypeSetupDone, d)
	_ = a.sendCurrent(nodeproto.TypeFacts, CollectFacts(a.Version)) // the new state, at once
}
