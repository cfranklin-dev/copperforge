package nodeagent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// The systemd units. An update exits 3 (cmd/coppersmith's exitRestart):
// SuccessExitStatus makes that a clean exit, so it does not trigger
// OnFailure, and RestartForceExitStatus still restarts the service on the
// new binary. Without them systemd runs OnFailure on that first exit and
// the rollback undoes every update before the new binary starts. Any
// other failure is restarted too; when the unit fails, OnFailure runs
// coppersmith-rollback, which puts the previous binary back (kept as
// PrevPath during an update) and starts the service again. A clean exit
// (revoked) is not restarted.
const (
	RollbackUnitPath = "/etc/systemd/system/coppersmith-rollback.service"
	RollbackUnitName = "coppersmith-rollback.service"
	PrevPath         = BinaryPath + ".prev"

	serviceUnit = `[Unit]
Description=Copperforge coppersmith node agent
After=network-online.target
Wants=network-online.target
StartLimitIntervalSec=300
StartLimitBurst=3
OnFailure=coppersmith-rollback.service

[Service]
ExecStart=/usr/local/bin/coppersmith run
Restart=on-failure
RestartSec=10
SuccessExitStatus=3
RestartForceExitStatus=3

[Install]
WantedBy=multi-user.target
`
	rollbackUnit = `[Unit]
Description=Roll the coppersmith agent back to its previous binary

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'if [ -x /usr/local/bin/coppersmith.prev ]; then mv -f /usr/local/bin/coppersmith.prev /usr/local/bin/coppersmith && systemctl reset-failed coppersmith.service && systemctl start --no-block coppersmith.service; fi'
`
)

// InstallService writes the systemd units, reloads systemd and enables
// and starts the agent (the install script's last step).
func (a *Agent) InstallService(ctx context.Context) error {
	if _, err := a.EnsureUnits(ctx); err != nil {
		return err
	}
	return a.Exec(ctx, "systemctl", "enable", "--now", UnitName)
}

// EnsureUnits writes the units when they differ from this binary's and
// reloads systemd, so an updated agent also updates its units. It
// reports whether anything changed.
func (a *Agent) EnsureUnits(ctx context.Context) (bool, error) {
	changed := false
	for _, u := range []struct{ path, body string }{{a.unitPath(), serviceUnit}, {a.rollbackPath(), rollbackUnit}} {
		if u.path == "" {
			continue
		}
		old, err := os.ReadFile(u.path)
		if err == nil && string(old) == u.body {
			continue
		}
		if err := writeFileAtomic(u.path, []byte(u.body), 0o644); err != nil {
			return changed, err
		}
		changed = true
	}
	if changed && a.Exec != nil {
		return true, a.Exec(ctx, "systemctl", "daemon-reload")
	}
	return changed, nil
}

// The paths come only from the Agent's fields (New sets the real ones), so
// an Agent built in a test never touches the system's files; an empty
// path is skipped.
func (a *Agent) unitPath() string     { return a.UnitPath }
func (a *Agent) rollbackPath() string { return a.RollbackUnitPath }
func (a *Agent) prevPath() string {
	if a.BinaryPath == "" {
		return ""
	}
	return a.BinaryPath + ".prev"
}

// smokeTest runs a downloaded binary's `version` command and checks that
// it prints the expected version, so a binary that cannot start is never
// installed.
func smokeTest(ctx context.Context, path, want string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	if err != nil {
		return fmt.Errorf("the new binary does not run: %w", err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		return fmt.Errorf("the new binary reports version %q, want %q", got, want)
	}
	return nil
}

// copyFile copies src to dst (mode 0755), replacing dst.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// installUpdate checks a downloaded binary (SHA-256, then the smoke test),
// keeps the running binary as the rollback copy and renames the new one
// into place.
func (a *Agent) installUpdate(ctx context.Context, r io.Reader, sum []byte, version string) error {
	path := a.binaryPath()
	if path == "" {
		return errors.New("no binary path configured")
	}
	tmp := path + ".new"
	if err := writeChecked(tmp, r, sum); err != nil {
		return err
	}
	if a.Smoke != nil {
		if err := a.Smoke(ctx, tmp, version); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if _, err := os.Stat(path); err == nil {
		if err := copyFile(path, a.prevPath()); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("keep the previous binary: %w", err)
		}
	}
	return os.Rename(tmp, path)
}

// forgetPrevious removes the rollback copy once the running binary has
// proven itself by connecting.
func (a *Agent) forgetPrevious() {
	if a.prevPath() == "" {
		return
	}
	if err := os.Remove(a.prevPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.Log.Warn("remove the previous binary", "err", err)
	}
}

// writeChecked writes r to path (mode 0755) and checks its SHA-256.
func writeChecked(path string, r io.Reader, want []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	h := newSHA256()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !bytes.Equal(h.Sum(nil), want) {
		err = errors.New("checksum mismatch")
	}
	if err != nil {
		os.Remove(path)
		return err
	}
	return os.Chmod(path, 0o755)
}
