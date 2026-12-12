// Package logbuf keeps the most recent lines of Copperforge's own log in
// memory, so the administrator can download them with the diagnostics
// export (issue #168) without shell access to the container.
package logbuf

import (
	"bytes"
	"sync"
)

// MaxLine caps one kept line; longer lines are cut.
const MaxLine = 16 << 10

// Ring is an io.Writer that keeps the last lines written to it. It is safe
// for concurrent use. The zero value keeps nothing; use New.
type Ring struct {
	mu    sync.Mutex
	lines [][]byte
	next  int
	full  bool
	part  []byte // an unfinished line
}

// New returns a ring that keeps the last n lines.
func New(n int) *Ring {
	if n < 1 {
		n = 1
	}
	return &Ring{lines: make([][]byte, n)}
}

// Write stores p, split into lines. It never fails.
func (r *Ring) Write(p []byte) (int, error) {
	if r == nil || len(r.lines) == 0 {
		return len(p), nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	rest := p
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			r.part = appendCapped(r.part, rest)
			break
		}
		line := appendCapped(r.part, rest[:i])
		r.part = nil
		r.lines[r.next] = line
		r.next = (r.next + 1) % len(r.lines)
		if r.next == 0 {
			r.full = true
		}
		rest = rest[i+1:]
	}
	return len(p), nil
}

func appendCapped(dst, src []byte) []byte {
	if room := MaxLine - len(dst); room < len(src) {
		if room <= 0 {
			return dst
		}
		src = src[:room]
	}
	return append(dst, src...)
}

// Lines returns the kept lines, oldest first, each ending in a newline.
func (r *Ring) Lines() []byte {
	if r == nil || len(r.lines) == 0 {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var b bytes.Buffer
	add := func(ls [][]byte) {
		for _, l := range ls {
			if l != nil {
				b.Write(l)
				b.WriteByte('\n')
			}
		}
	}
	if r.full {
		add(r.lines[r.next:])
	}
	add(r.lines[:r.next])
	return b.Bytes()
}
