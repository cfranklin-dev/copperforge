package nodeagent

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/nodeproto"
)

// ErrBusy means Copperforge reported a setup, deployment or check running
// on this node, so `coppersmith update` did not restart the agent.
var ErrBusy = errors.New("a setup, deployment or check is running on this node; try again when it has finished, or pass --force")

// UpdateOptions are the flags of `coppersmith update`.
type UpdateOptions struct {
	// Force installs and restarts even when the version is current or
	// Copperforge reports the node busy.
	Force bool
	// Out receives the progress (the terminal).
	Out io.Writer
	// BuildWait is how long to wait while Copperforge builds the agent
	// (15 minutes when zero); BuildRetry the delay between tries (10s).
	BuildWait, BuildRetry time.Duration
	// WatchTimeout bounds waiting for the restarted service to connect
	// (90 seconds when zero).
	WatchTimeout time.Duration
}

// WatchFunc follows the restarted service from since and returns nil once
// it has connected to Copperforge, printing what it logs to out.
type WatchFunc func(ctx context.Context, since time.Time, out io.Writer) error

// UpdateNow is `coppersmith update` (issue #145): it downloads the binary
// Copperforge serves with a signed request, installs it the way a
// self-update does (SHA-256, smoke test, previous binary kept for the
// rollback unit), restarts the service and follows its log until it has
// reconnected, so the administrator sees the result in the terminal.
func (a *Agent) UpdateNow(ctx context.Context, o UpdateOptions) error {
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	cfg, err := a.Dir.LoadConfig()
	if err != nil {
		return err
	}
	priv, err := a.Dir.Key()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "This agent:        %s\n", a.Version)
	fmt.Fprintf(out, "Asking Copperforge (%s) for the current agent...\n", cfg.URL)
	resp, err := a.downloadWhenBuilt(ctx, cfg, priv, o, out)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	version := strings.TrimSpace(resp.Header.Get(nodeproto.HeaderVersion))
	if version == "" || len(version) > 128 {
		return errors.New("Copperforge did not say which version it serves (is it older than this agent?)")
	}
	fmt.Fprintf(out, "Copperforge serves: %s\n", version)
	if version == a.Version && !o.Force {
		fmt.Fprintln(out, "Already up to date. Pass --force to reinstall and restart anyway.")
		return nil
	}
	if resp.Header.Get(nodeproto.HeaderBusy) == "1" {
		if !o.Force {
			return ErrBusy
		}
		fmt.Fprintln(out, "Warning: Copperforge reports a setup, deployment or check running on this node; restarting anyway (--force).")
	}
	want, err := hex.DecodeString(resp.Header.Get(nodeproto.HeaderSHA256))
	if err != nil || len(want) != 32 {
		return errors.New("Copperforge sent no valid checksum with the binary")
	}
	fmt.Fprintln(out, "Downloading, checking the SHA-256 and test-starting the new binary...")
	if err := a.installUpdate(ctx, io.LimitReader(resp.Body, maxBinary), want, version); err != nil {
		return fmt.Errorf("the update was not installed: %w", err)
	}
	fmt.Fprintf(out, "Installed %s (the previous binary is kept until the new one connects).\n", a.binaryPath())
	if a.Exec == nil {
		return nil
	}
	if _, err := a.EnsureUnits(ctx); err != nil {
		fmt.Fprintf(out, "Warning: could not update the systemd units: %v\n", err)
	}
	since := time.Now()
	fmt.Fprintln(out, "Restarting "+UnitName+"...")
	if err := a.Exec(ctx, "systemctl", "restart", UnitName); err != nil {
		return err
	}
	watch := a.Watch
	if watch == nil {
		watch = watchJournal
	}
	timeout := o.WatchTimeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := watch(wctx, since, out); err != nil {
		return fmt.Errorf("%w; if it keeps failing, systemd puts the previous binary back (see journalctl -u %s)", err, UnitName)
	}
	fmt.Fprintf(out, "Done: the agent runs %s and is connected to Copperforge.\n", version)
	return nil
}

// downloadWhenBuilt makes the signed download, waiting while Copperforge
// builds the agent (503).
func (a *Agent) downloadWhenBuilt(ctx context.Context, cfg Config, key ed25519.PrivateKey, o UpdateOptions, out io.Writer) (*http.Response, error) {
	wait, retry := o.BuildWait, o.BuildRetry
	if wait <= 0 {
		wait = 15 * time.Minute
	}
	if retry <= 0 {
		retry = 10 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		resp, err := a.signedDownload(ctx, cfg, key)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable || time.Now().After(deadline) {
			return nil, fmt.Errorf("download refused (%s): %s", resp.Status, strings.TrimSpace(string(msg)))
		}
		fmt.Fprintf(out, "  Copperforge is building the agent; retrying in %s...\n", retry)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retry):
		}
	}
}

// Messages the service logs that end the watch.
const (
	logConnected = "connected to Copperforge"
	logPending   = "pending approval"
	logRevoked   = "Copperforge refused this node"
)

// watchJournal polls the service's journal since the restart, printing new
// lines, until it logs a connection (nil), the node is refused or the unit
// failed (an error), or ctx ends.
func watchJournal(ctx context.Context, since time.Time, out io.Writer) error {
	printed := 0
	for {
		raw, _ := exec.CommandContext(ctx, "journalctl", "-u", UnitName, "-o", "cat", "--no-pager",
			"--since", "@"+strconv.FormatInt(since.Unix(), 10)).Output()
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) == 1 && lines[0] == "" {
			lines = nil
		}
		for ; printed < len(lines); printed++ {
			fmt.Fprintln(out, "  | "+lines[printed])
		}
		if err := journalVerdict(lines); err != errWatching {
			return err
		}
		state, _ := exec.CommandContext(ctx, "systemctl", "is-active", UnitName).Output()
		if strings.TrimSpace(string(state)) == "failed" {
			return errors.New("the service failed to start")
		}
		select {
		case <-ctx.Done():
			return errors.New("the agent did not connect within the time allowed")
		case <-time.After(time.Second):
		}
	}
}

var errWatching = errors.New("still watching")

// journalVerdict reads the service's log lines since the restart.
func journalVerdict(lines []string) error {
	for _, l := range lines {
		switch {
		case strings.Contains(l, logConnected):
			return nil
		case strings.Contains(l, logRevoked):
			return errors.New("Copperforge refused this node (rejected or deleted)")
		case strings.Contains(l, logPending):
			return errors.New("the node is waiting for approval in Copperforge")
		}
	}
	return errWatching
}
