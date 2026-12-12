package nodeagent

import (
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/nodeproto"
)

func TestLogManager(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app.log")
	_ = os.WriteFile(file, []byte("old line\n"), 0o644)
	var mu sync.Mutex
	var sent []nodeproto.LogLines
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		TailCommand: func(src nodeproto.LogSource) (*exec.Cmd, error) {
			return exec.Command("tail", "-n", "200", "-F", "--", src.Target), nil
		}}
	a.setSend(func(typ string, v any) error {
		mu.Lock()
		defer mu.Unlock()
		if l, ok := v.(nodeproto.LogLines); ok {
			sent = append(sent, l)
		}
		return nil
	})
	m := newLogManager(a)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := nodeproto.LogSource{Kind: nodeproto.LogFile, Target: file}
	m.configure(ctx, []nodeproto.LogSource{src})
	waitCond(t, "buffered old line", func() bool { return strings.Contains(strings.Join(m.snapshot().Lines[file], "\n"), "old line") })

	// Not watched: nothing is sent. Watched: new lines are.
	appendLine := func(s string) {
		f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
		_, _ = f.WriteString(s + "\n")
		f.Close()
	}
	appendLine("unwatched")
	waitCond(t, "buffered", func() bool { return strings.Contains(strings.Join(m.snapshot().Lines[file], "\n"), "unwatched") })
	m.flush()
	m.setWatch(true)
	appendLine("watched-1")
	waitCond(t, "streamed", func() bool {
		m.flush()
		mu.Lock()
		defer mu.Unlock()
		for _, l := range sent {
			if l.Source == file && strings.Contains(strings.Join(l.Lines, "\n"), "watched-1") {
				return true
			}
		}
		return false
	})
	mu.Lock()
	for _, l := range sent {
		if strings.Contains(strings.Join(l.Lines, "\n"), "unwatched") {
			t.Error("a line from before watching was streamed")
		}
	}
	mu.Unlock()

	// The ring keeps the last LogBuffer lines.
	var many strings.Builder
	for i := 0; i < nodeproto.LogBuffer+50; i++ {
		many.WriteString("bulk\n")
	}
	f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(many.String())
	f.Close()
	waitCond(t, "ring full", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.tails[file].lines) == nodeproto.LogBuffer
	})
	if n := len(m.snapshot().Lines[file]); n != snapshotLines {
		t.Fatalf("snapshot of %d lines, want %d", n, snapshotLines)
	}

	// Removing the source stops its tail; invalid configs are ignored.
	m.configure(ctx, []nodeproto.LogSource{{Kind: nodeproto.LogFile, Target: "relative"}})
	if _, ok := m.snapshot().Lines[file]; !ok {
		t.Fatal("an invalid config replaced the sources")
	}
	m.configure(ctx, nil)
	if len(m.snapshot().Lines) != 0 {
		t.Fatal("the source was not removed")
	}
}

func TestLogTailRestarts(t *testing.T) {
	old := logRestart
	logRestart = 20 * time.Millisecond
	t.Cleanup(func() { logRestart = old })
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		TailCommand: func(src nodeproto.LogSource) (*exec.Cmd, error) {
			return exec.Command("sh", "-c", "echo tick; exit 3"), nil
		}}
	m := newLogManager(a)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.configure(ctx, []nodeproto.LogSource{{Kind: nodeproto.LogJournal, Target: "x.service"}})
	waitCond(t, "restarts", func() bool {
		s := m.snapshot()
		return len(s.Lines["journal:x.service"]) >= 3 && strings.Contains(s.Status["journal:x.service"], "retrying")
	})
}

func TestIsCurrentLog(t *testing.T) {
	for p, want := range map[string]bool{"/var/log/syslog": true, "/var/log/syslog.1": false, "/var/log/nginx/error.log": true,
		"/var/log/nginx/error.log.2.gz": false, "/var/log/wtmp": false, "/var/log/dpkg.log": true} {
		if isCurrentLog(p) != want {
			t.Errorf("%s: %v", p, !want)
		}
	}
}

func TestReadLinesOverlong(t *testing.T) {
	long := strings.Repeat("x", 3<<20)
	var got []string
	readLines(strings.NewReader("a\n"+long+"\nb\nlast-no-newline"), func(s string) { got = append(got, s) })
	if len(got) != 4 || got[0] != "a" || got[2] != "b" || got[3] != "last-no-newline" {
		t.Fatalf("lines %d: %q %q", len(got), got[0], got[len(got)-1])
	}
	if len(got[1]) > nodeproto.MaxLogLine+8 || !strings.HasSuffix(got[1], " …") {
		t.Fatalf("overlong line kept %d bytes", len(got[1]))
	}
}

// TestLogTailRestartsLeakNothing: a tail that keeps exiting must not leave
// a goroutine (holding a reaped PID to kill later) per restart.
func TestLogTailRestartsLeakNothing(t *testing.T) {
	old := logRestart
	logRestart = 2 * time.Millisecond
	t.Cleanup(func() { logRestart = old })
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		TailCommand: func(src nodeproto.LogSource) (*exec.Cmd, error) { return exec.Command("true"), nil }}
	m := newLogManager(a)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := runtime.NumGoroutine()
	var starts int
	a.TailCommand = func(src nodeproto.LogSource) (*exec.Cmd, error) {
		m.mu.Lock()
		starts++
		m.mu.Unlock()
		return exec.Command("true"), nil
	}
	m.configure(ctx, []nodeproto.LogSource{{Kind: nodeproto.LogJournal, Target: "x.service"}})
	waitCond(t, "restarts", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return starts >= 60 })
	if n := runtime.NumGoroutine() - base; n > 10 {
		t.Fatalf("%d goroutines left after 60 restarts", n)
	}
}

func TestSnapshotAndBatchBounded(t *testing.T) {
	var sent []int
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	a.setSend(func(typ string, v any) error {
		if l, ok := v.(nodeproto.LogLines); ok {
			size := 0
			for _, s := range l.Lines {
				size += len(s)
			}
			sent = append(sent, size)
		}
		return nil
	})
	m := newLogManager(a)
	long := strings.Repeat("y", nodeproto.MaxLogLine)
	for i := 0; i < nodeproto.MaxLogSources; i++ {
		key := "/var/log/f" + strconv.Itoa(i)
		tl := &logTail{}
		m.tails[key] = tl
		for j := 0; j < nodeproto.LogBuffer; j++ {
			tl.lines = append(tl.lines, long)
		}
	}
	snap := m.snapshot()
	total := 0
	for _, ls := range snap.Lines {
		for _, l := range ls {
			total += len(l)
		}
	}
	if total > maxSnapshotBytes || len(snap.Lines) != nodeproto.MaxLogSources {
		t.Fatalf("snapshot of %d bytes", total)
	}
	m.watch = true
	tl := m.tails["/var/log/f0"]
	for j := 0; j < 500; j++ {
		m.add("/var/log/f0", tl, long)
	}
	m.flush()
	if len(sent) < 4 {
		t.Fatalf("a 1 MB burst went out in %d messages", len(sent))
	}
	for _, n := range sent {
		if n > maxBatchBytes {
			t.Fatalf("a batch of %d bytes", n)
		}
	}
}
