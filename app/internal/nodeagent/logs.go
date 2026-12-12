package nodeagent

import (
	"bufio"
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"copperforge/internal/nodeproto"
)

// Monitored logs (issue #126 phase 4). Every configured source is tailed
// continuously as coppersmith (never root: an administrator chooses the
// paths), the last nodeproto.LogBuffer lines are kept, and new lines are
// sent while Copperforge watches. Tails belong to the process, not the
// connection, so history survives reconnects.

// logRestart is how long a tail that exited waits before it starts again.
var logRestart = 10 * time.Second

// Message budgets: the hub reads at most 1 MiB per message, so snapshots
// and batches stay well under it.
const (
	maxSnapshotBytes = 512 << 10 // one snapshot, every source together
	maxBatchBytes    = 256 << 10 // one log_lines message
	snapshotLines    = 300       // lines per source in a snapshot
)

// tailCommand builds the command that follows a source, as coppersmith.
func tailCommand(src nodeproto.LogSource) (*exec.Cmd, error) {
	u, err := lookupAppUser()
	if err != nil {
		return nil, err
	}
	var cmd *exec.Cmd
	switch src.Kind {
	case nodeproto.LogFile:
		cmd = exec.Command("tail", "-n", "200", "-F", "--", src.Target)
	case nodeproto.LogJournal:
		cmd = exec.Command("journalctl", "-u", src.Target, "-f", "-n", "200", "-o", "short-iso", "--no-pager")
	default:
		cmd = exec.Command("docker", "logs", "-f", "--tail", "200", "--timestamps", src.Target)
	}
	return u.asUser(cmd), nil
}

// logTail is one followed source.
type logTail struct {
	src    nodeproto.LogSource
	cancel context.CancelFunc
	lines  []string // ring of the last LogBuffer lines
	status string   // "" while tailing, else why not
}

// logManager runs the tails.
type logManager struct {
	agent *Agent
	mu    sync.Mutex
	tails map[string]*logTail // by LogSource.String()
	order []string
	watch bool
	batch map[string][]string // lines not sent yet, while watching
}

func newLogManager(a *Agent) *logManager {
	return &logManager{agent: a, tails: map[string]*logTail{}, batch: map[string][]string{}}
}

// configure starts tails for new sources and stops removed ones.
func (m *logManager) configure(ctx context.Context, srcs []nodeproto.LogSource) {
	if nodeproto.ValidLogSources(srcs) != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]nodeproto.LogSource{}
	m.order = m.order[:0]
	for _, s := range srcs {
		want[s.String()] = s
		m.order = append(m.order, s.String())
	}
	for key, t := range m.tails {
		if _, ok := want[key]; !ok {
			t.cancel()
			delete(m.tails, key)
			delete(m.batch, key)
		}
	}
	for key, src := range want {
		if _, ok := m.tails[key]; ok {
			continue
		}
		tctx, cancel := context.WithCancel(ctx)
		t := &logTail{src: src, cancel: cancel}
		m.tails[key] = t
		go m.follow(tctx, key, t)
	}
}

// follow runs a source's tail command, restarting it when it exits.
func (m *logManager) follow(ctx context.Context, key string, t *logTail) {
	newCmd := m.agent.TailCommand
	if newCmd == nil {
		newCmd = tailCommand
	}
	for ctx.Err() == nil {
		status := m.runTail(ctx, key, t, newCmd)
		m.mu.Lock()
		t.status = status
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(logRestart):
		}
	}
}

func (m *logManager) runTail(ctx context.Context, key string, t *logTail, newCmd func(nodeproto.LogSource) (*exec.Cmd, error)) string {
	cmd, err := newCmd(t.src)
	if err != nil {
		return err.Error()
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return "could not start: " + err.Error()
	}
	m.mu.Lock()
	t.status = ""
	m.mu.Unlock()
	exited := make(chan struct{})
	done := make(chan error, 1)
	go func() { err := cmd.Wait(); close(exited); pw.Close(); done <- err }()
	// Kill the tail's process group when the source is removed, but only
	// while the process lives: a PID is reused once it is reaped, and this
	// runs as root.
	go func() {
		select {
		case <-ctx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		case <-exited:
		}
	}()
	readLines(pr, func(line string) { m.add(key, t, line) })
	if err := <-done; err != nil && ctx.Err() == nil {
		return "the tail stopped (" + err.Error() + "); retrying"
	}
	return "the tail stopped; retrying"
}

// readLines calls fn with each line of r, cut to nodeproto.MaxLogLine
// bytes; the rest of an overlong line is skipped, never stopping the read.
func readLines(r io.Reader, fn func(string)) {
	br := bufio.NewReaderSize(r, 16<<10)
	var cur []byte
	over := false
	for {
		frag, isPrefix, err := br.ReadLine()
		if len(frag) > 0 && !over {
			room := nodeproto.MaxLogLine - len(cur)
			if len(frag) > room {
				cur, over = append(cur, frag[:room]...), true
			} else {
				cur = append(cur, frag...)
			}
		}
		if err != nil {
			if len(cur) > 0 {
				fn(lineText(cur, over))
			}
			return
		}
		if !isPrefix {
			fn(lineText(cur, over))
			cur, over = cur[:0], false
		}
	}
}

func lineText(b []byte, cut bool) string {
	s := strings.ToValidUTF8(string(b), "?")
	if cut {
		s += " …"
	}
	return s
}

func (m *logManager) add(key string, t *logTail, line string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.lines = append(t.lines, line)
	if over := len(t.lines) - nodeproto.LogBuffer; over > 0 {
		t.lines = append([]string(nil), t.lines[over:]...)
	}
	if m.watch && m.tails[key] == t {
		b := append(m.batch[key], line)
		if over := len(b) - 500; over > 0 {
			b = b[over:] // a flood: the browser gets the latest lines
		}
		m.batch[key] = b
	}
}

// setWatch turns streaming on or off.
func (m *logManager) setWatch(on bool) {
	m.mu.Lock()
	m.watch = on
	if !on {
		m.batch = map[string][]string{}
	}
	m.mu.Unlock()
}

// flush sends the batched lines, in messages of at most maxBatchBytes.
func (m *logManager) flush() {
	m.mu.Lock()
	batch := m.batch
	m.batch = map[string][]string{}
	m.mu.Unlock()
	for key, lines := range batch {
		for len(lines) > 0 {
			n, size := 0, 0
			for n < len(lines) && (n == 0 || size+len(lines[n]) < maxBatchBytes) {
				size += len(lines[n]) + 8
				n++
			}
			_ = m.agent.sendCurrent(nodeproto.TypeLogLines, nodeproto.LogLines{Source: key, Lines: lines[:n]})
			lines = lines[n:]
		}
	}
}

// run flushes batches until ctx ends.
func (m *logManager) run(ctx context.Context) {
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.flush()
		}
	}
}

// snapshot returns the latest buffered lines of every source (at most
// snapshotLines each, and maxSnapshotBytes in all, shared evenly) and
// their state.
func (m *logManager) snapshot() nodeproto.LogsSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := nodeproto.LogsSnapshot{Lines: map[string][]string{}, Status: map[string]string{}}
	if len(m.tails) == 0 {
		return out
	}
	budget := maxSnapshotBytes / len(m.tails)
	for key, t := range m.tails {
		start, size := len(t.lines), 0
		for start > 0 && len(t.lines)-start < snapshotLines && size+len(t.lines[start-1]) < budget {
			start--
			size += len(t.lines[start]) + 8
		}
		out.Lines[key] = append([]string{}, t.lines[start:]...)
		out.Status[key] = t.status
	}
	return out
}
