package nodeagent

import (
	"io"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/nodeproto"
)

// collector gathers what the agent sends.
type collector struct {
	mu    sync.Mutex
	out   map[string]*strings.Builder
	exits map[string]string
}

func (c *collector) send(typ string, v any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch m := v.(type) {
	case nodeproto.ShellData:
		if c.out[m.ID] == nil {
			c.out[m.ID] = &strings.Builder{}
		}
		c.out[m.ID].Write(m.Data)
	case nodeproto.ShellExit:
		c.exits[m.ID] = m.Reason
	}
	return nil
}

func (c *collector) output(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if b := c.out[id]; b != nil {
		return b.String()
	}
	return ""
}

func (c *collector) exit(id string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.exits[id]
	return r, ok
}

func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestShell(t *testing.T) {
	a := &Agent{Log: slog.New(slog.NewTextHandler(io.Discard, nil)), ShellCommand: func() (*exec.Cmd, error) {
		return exec.Command("/bin/sh"), nil
	}}
	c := &collector{out: map[string]*strings.Builder{}, exits: map[string]string{}}
	var sh shells
	a.openShell(&sh, nodeproto.ShellOpen{ID: "shell-one", Cols: 80, Rows: 24}, c.send)
	sh.input(nodeproto.ShellData{ID: "shell-one", Data: []byte("echo hello-$((40+2)); stty size\n")})
	waitCond(t, "output", func() bool { return strings.Contains(c.output("shell-one"), "hello-42") })
	sh.resize(nodeproto.ShellResize{ID: "shell-one", Cols: 100, Rows: 30})
	sh.input(nodeproto.ShellData{ID: "shell-one", Data: []byte("stty size\n")})
	waitCond(t, "resize", func() bool { return strings.Contains(c.output("shell-one"), "30 100") })

	// At most MaxShells at once.
	for _, id := range []string{"shell-two", "shell-three"} {
		a.openShell(&sh, nodeproto.ShellOpen{ID: id, Cols: 80, Rows: 24}, c.send)
	}
	a.openShell(&sh, nodeproto.ShellOpen{ID: "shell-four", Cols: 80, Rows: 24}, c.send)
	if r, ok := c.exit("shell-four"); !ok || !strings.Contains(r, "at most 3") {
		t.Fatalf("a fourth shell: %q %v", r, ok)
	}
	// exit ends a shell; close and closeAll kill the others.
	sh.input(nodeproto.ShellData{ID: "shell-one", Data: []byte("exit\n")})
	waitCond(t, "exit", func() bool { _, ok := c.exit("shell-one"); return ok })
	sh.close("shell-two")
	sh.closeAll()
	waitCond(t, "all closed", func() bool {
		_, a := c.exit("shell-two")
		_, b := c.exit("shell-three")
		return a && b
	})
	sh.mu.Lock()
	left := len(sh.byID)
	sh.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d shells left", left)
	}
	a.openShell(&sh, nodeproto.ShellOpen{ID: "bad id!", Cols: 80, Rows: 24}, c.send)
	if _, ok := c.exit("bad id!"); ok {
		t.Fatal("a shell with an invalid ID was answered")
	}
}
