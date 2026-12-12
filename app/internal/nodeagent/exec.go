package nodeagent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"copperforge/internal/nodeproto"
)

// App execs (issue #126 phase 5): scripts Copperforge sends run as the
// coppersmith user only. appCommand refuses to build a command when it
// cannot drop to that user, so nothing ever runs as root by mistake.

// appCommand builds a command that runs as coppersmith; it fails closed.
func appCommand(name string, args ...string) (*exec.Cmd, error) {
	u, err := lookupAppUser()
	if err != nil {
		return nil, err
	}
	if u.cred == nil || u.cred.Uid == 0 || u.cred.Gid == 0 {
		return nil, errors.New("refusing to run as root: the coppersmith user resolves to uid or gid 0")
	}
	return u.asUser(exec.Command(name, args...)), nil
}

// execWrapper moves into ~/apps/<dir> ($1, "" = the home directory) and
// runs the script from stdin with the remaining arguments.
const execWrapper = `d=$1; shift
if [ -n "$d" ]; then cd "$HOME/apps/$d" || { echo "~/apps/$d does not exist on this node: deploy the app first" >&2; exit 1; }; else cd "$HOME"; fi
exec sh -e -s -- "$@"`

// extractScript unpacks a release (stdin) into a fresh directory and swaps
// it in, so nothing a previous release left (a symlink, say) can redirect
// the extraction. A server-only .env is carried over when it is a regular
// file. The previous release stays as ~/apps/.<dir>.old until the deploy
// script succeeds (keepScript) or is put back if it fails (restoreScript),
// so a failed deployment leaves the running app's files in place. $1 is
// the app directory's name (validated).
const extractScript = `set -e
mkdir -p "$HOME/apps"
app="$HOME/apps/$1"; new="$HOME/apps/.$1.new"; old="$HOME/apps/.$1.old"
rm -rf "$new" "$old"
mkdir "$new"
tar -xzf - -C "$new" --no-same-owner
if [ -f "$app/.env" ] && [ ! -L "$app/.env" ]; then cp -p "$app/.env" "$new/.env"; fi
if [ -e "$app" ] || [ -L "$app" ]; then mv "$app" "$old"; fi
mv "$new" "$app"
echo "Release unpacked into ~/apps/$1"`

// keepScript drops the previous release once the new one started.
const keepScript = `rm -rf "$HOME/apps/.$1.old"`

// restoreScript puts the previous release back after a failed deploy
// script (when there was one).
const restoreScript = `set -e
app="$HOME/apps/$1"; old="$HOME/apps/.$1.old"
if [ -e "$old" ]; then rm -rf "$app"; mv "$old" "$app"; echo "The previous release was put back in ~/apps/$1"; fi`

// execRun is one running exec.
type execRun struct {
	dir    string
	cancel context.CancelFunc
}

// execs are the running execs; they belong to the process, not the
// connection (a deploy keeps going if the connection drops).
type execs struct {
	mu      sync.Mutex
	running map[string]*execRun
}

func (a *Agent) execsRunning() bool {
	a.execs.mu.Lock()
	defer a.execs.mu.Unlock()
	return len(a.execs.running) > 0
}

// startExec runs an exec in the background and replies when it ends.
func (a *Agent) startExec(cfg Config, priv ed25519.PrivateKey, msgID string, req nodeproto.AppExec) {
	reply := func(d nodeproto.AppExecDone) {
		m, _ := nodeproto.NewMsg(nodeproto.TypeAppExecDone, d)
		m.ID = msgID
		_ = a.sendCurrentMsg(m)
	}
	if err := req.Validate(); err != nil {
		reply(nodeproto.AppExecDone{ID: req.ID, Exit: -1, Error: err.Error()})
		return
	}
	a.execs.mu.Lock()
	if a.execs.running == nil {
		a.execs.running = map[string]*execRun{}
	}
	busy := len(a.execs.running) >= nodeproto.MaxAppExecs
	for _, r := range a.execs.running {
		busy = busy || (req.Dir != "" && r.dir == req.Dir && req.Release != nil)
	}
	if _, dup := a.execs.running[req.ID]; dup || busy {
		a.execs.mu.Unlock()
		reply(nodeproto.AppExecDone{ID: req.ID, Exit: -1, Error: "the node is busy with another run for this app; try again when it ends"})
		return
	}
	base := a.setupCtx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, time.Duration(req.Timeout)*time.Second)
	a.execs.running[req.ID] = &execRun{dir: req.Dir, cancel: cancel}
	a.execs.mu.Unlock()
	go func() {
		d := a.runExec(ctx, cfg, priv, req)
		cancel()
		// Before the reply, so the next run for this app is not refused as
		// busy when it follows at once.
		a.execs.mu.Lock()
		delete(a.execs.running, req.ID)
		a.execs.mu.Unlock()
		reply(d)
	}()
}

// cancelExec stops an exec.
func (a *Agent) cancelExec(id string) {
	a.execs.mu.Lock()
	r := a.execs.running[id]
	a.execs.mu.Unlock()
	if r != nil {
		r.cancel()
	}
}

func (a *Agent) newAppCommand(name string, args ...string) (*exec.Cmd, error) {
	if a.AppCommand != nil {
		return a.AppCommand(name, args...)
	}
	return appCommand(name, args...)
}

// runExec downloads and extracts the release, if any, then runs the script.
func (a *Agent) runExec(ctx context.Context, cfg Config, priv ed25519.PrivateKey, req nodeproto.AppExec) nodeproto.AppExecDone {
	out := &execOutput{id: req.ID, send: a.sendCurrent, capture: req.Capture}
	defer out.flush()
	fail := func(format string, args ...any) nodeproto.AppExecDone {
		out.flush()
		return nodeproto.AppExecDone{ID: req.ID, Exit: -1, Error: fmt.Sprintf(format, args...), Output: out.tail()}
	}
	if req.Release != nil {
		f, err := a.downloadRelease(ctx, cfg, priv, *req.Release)
		if err != nil {
			return fail("download the release: %v", err)
		}
		defer os.Remove(f.Name())
		defer f.Close()
		cmd, err := a.newAppCommand("sh", "-e", "-c", extractScript, "sh", req.Dir)
		if err != nil {
			return fail("%v", err)
		}
		cmd.Stdin = f
		if code, err := runGroup(ctx, cmd, out); err != nil || code != 0 {
			return fail("unpack the release (exit %d): %v", code, err)
		}
	}
	cmd, err := a.newAppCommand("sh", append([]string{"-e", "-c", execWrapper, "sh", req.Dir}, req.Args...)...)
	if err != nil {
		return fail("%v", err)
	}
	cmd.Env = append(cmd.Env, req.Env...)
	cmd.Stdin = strings.NewReader(req.Script)
	code, err := runGroup(ctx, cmd, out)
	if req.Release != nil {
		finish := keepScript
		if code != 0 || err != nil || ctx.Err() != nil {
			finish = restoreScript
		}
		if c, cerr := a.newAppCommand("sh", "-e", "-c", finish, "sh", req.Dir); cerr == nil {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
			_, _ = runGroup(fctx, c, out)
			cancel()
		}
	}
	d := nodeproto.AppExecDone{ID: req.ID, Exit: code, Output: out.tail()}
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		d.Exit, d.Error = -1, "timed out"
	case ctx.Err() != nil:
		d.Exit, d.Error = -1, "canceled"
	case err != nil:
		d.Error = err.Error()
	}
	return d
}

// runGroup runs cmd in its own process group, killed when ctx ends (only
// while it lives: a reaped PID may be reused). It returns the exit code.
func runGroup(ctx context.Context, cmd *exec.Cmd, out io.Writer) (int, error) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	exited := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		case <-exited:
		}
	}()
	err := cmd.Wait()
	close(exited)
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, err
	}
	return 0, nil
}

// downloadRelease fetches a deployment's archive with a signed request
// into a root-only temporary file (never in the user's home) and checks
// its size and SHA-256.
func (a *Agent) downloadRelease(ctx context.Context, cfg Config, priv ed25519.PrivateKey, rel nodeproto.Release) (*os.File, error) {
	url := cfg.URL + nodeproto.ArchivePath + strconv.FormatInt(rel.DeploymentID, 10) + "/archive"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	now := time.Now().Unix()
	req.Header.Set(nodeproto.HeaderNode, strconv.FormatInt(cfg.NodeID, 10))
	req.Header.Set(nodeproto.HeaderTime, strconv.FormatInt(now, 10))
	req.Header.Set(nodeproto.HeaderSig, nodeproto.Sign(priv, nodeproto.ArchiveMessage(cfg.NodeID, rel.DeploymentID, now)))
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", resp.Status)
	}
	if err := os.MkdirAll(string(a.Dir), 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(string(a.Dir), "release-*.tgz")
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, rel.Size+1))
	if err == nil && n != rel.Size {
		err = fmt.Errorf("got %d bytes, want %d", n, rel.Size)
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != rel.SHA256 {
		err = errors.New("checksum mismatch")
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}

// execOutput streams an exec's output in bounded chunks and keeps its
// tail when captured.
type execOutput struct {
	id      string
	send    func(string, any) error
	capture bool
	mu      sync.Mutex
	buf     []byte
	last    time.Time
	keep    []byte
}

func (o *execOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.buf = append(o.buf, p...)
	if o.capture {
		o.keep = append(o.keep, p...)
		if over := len(o.keep) - nodeproto.MaxExecCapture; over > 0 {
			o.keep = append([]byte(nil), o.keep[over:]...)
		}
	}
	flush := len(o.buf) >= 32<<10 || time.Since(o.last) > 300*time.Millisecond
	o.mu.Unlock()
	if flush {
		o.flush()
	}
	return len(p), nil
}

func (o *execOutput) flush() {
	o.mu.Lock()
	buf := o.buf
	o.buf, o.last = nil, time.Now()
	o.mu.Unlock()
	for len(buf) > 0 {
		n := min(len(buf), nodeproto.MaxExecLogChunk)
		_ = o.send(nodeproto.TypeAppExecLog, nodeproto.AppExecLog{ID: o.id, Text: strings.ToValidUTF8(string(buf[:n]), "?")})
		buf = buf[n:]
	}
}

func (o *execOutput) tail() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.ToValidUTF8(string(bytes.Clone(o.keep)), "?")
}

// runFirewall applies only the firewall step (for a deployment's port),
// under the setup lock so it never runs beside a setup.
func (a *Agent) runFirewall(ctx context.Context, cfg nodeproto.SetupConfig) nodeproto.FirewallDone {
	if a.Sys == nil {
		return nodeproto.FirewallDone{Error: "this agent cannot change the firewall"}
	}
	if err := cfg.Validate(); err != nil {
		return nodeproto.FirewallDone{Error: err.Error()}
	}
	a.setupMu.Lock()
	if a.setupOn {
		a.setupMu.Unlock()
		return nodeproto.FirewallDone{Error: "a setup is running on the node; try again when it ends"}
	}
	a.setupOn = true
	a.setupMu.Unlock()
	defer func() {
		a.setupMu.Lock()
		a.setupOn = false
		a.setupMu.Unlock()
	}()
	var log bytes.Buffer
	st := &Setup{Sys: a.Sys, OS: ReadOSRelease(), Out: discardReporter{&log}}
	if a.Release != nil {
		st.OS = a.Release()
	}
	if cfg.Tunnel {
		st.WaitBus = 30 * time.Second
		if err := st.linger(ctx); err != nil {
			return nodeproto.FirewallDone{Error: err.Error()}
		}
	}
	detail, err := st.firewall(ctx, cfg)
	if err != nil {
		return nodeproto.FirewallDone{Error: err.Error()}
	}
	return nodeproto.FirewallDone{Detail: detail}
}

type discardReporter struct{ io.Writer }

func (discardReporter) Step(string, string, string) {}
