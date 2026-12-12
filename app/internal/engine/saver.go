package engine

import (
	"strings"
	"sync"
	"time"
)

// Partial output of a running step is saved every SaveInterval while it is
// small and every slowSaveFactor intervals once it passes slowSaveAfter
// bytes, so long steps do not rewrite a growing output every 2 s (issue #82).
const (
	slowSaveAfter  = 32 << 10
	slowSaveFactor = 5
)

// stepSaver collects a running step's streamed output and action summaries
// and persists them from its own goroutine, so the goroutine reading the
// model stream never waits for the database writer (issue #82). The stream
// callback only appends; a ticker saves the output when it changed, and
// queued action summaries are written as soon as the saver wakes, in order.
// The final output is written by FinishRunStep, not by the saver.
type stepSaver struct {
	interval   time.Duration
	saveOutput func(output string)
	saveAction func(summary string)

	mu       sync.Mutex
	buf      strings.Builder
	dirty    bool     // output changed since the last save
	actions  []string // summaries not yet written
	lastSave time.Time

	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	started bool
}

func newStepSaver(interval time.Duration, saveOutput, saveAction func(string)) *stepSaver {
	return &stepSaver{interval: interval, saveOutput: saveOutput, saveAction: saveAction,
		wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
}

// start launches the saver goroutine; close must follow.
func (s *stepSaver) start() {
	s.mu.Lock()
	s.lastSave = time.Now()
	s.started = true
	s.mu.Unlock()
	go s.run()
}

// close stops the saver after writing the queued action summaries. It does
// not save the output: the caller stores the final output itself.
func (s *stepSaver) close() {
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if !started {
		s.flushActions()
		return
	}
	close(s.stop)
	<-s.done
}

// append adds streamed text to the output.
func (s *stepSaver) append(text string) {
	s.mu.Lock()
	s.buf.WriteString(text)
	s.dirty = true
	s.mu.Unlock()
}

// output returns the output collected so far.
func (s *stepSaver) output() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// action queues an action summary and wakes the saver to write it.
func (s *stepSaver) action(summary string) {
	s.mu.Lock()
	s.actions = append(s.actions, summary)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *stepSaver) run() {
	defer close(s.done)
	t := time.NewTicker(s.interval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			s.flushActions()
			return
		case <-s.wake:
			s.flushActions()
		case <-t.C:
			s.flushActions()
			s.flushOutput()
		}
	}
}

func (s *stepSaver) flushActions() {
	s.mu.Lock()
	queued := s.actions
	s.actions = nil
	s.mu.Unlock()
	for _, a := range queued {
		s.saveAction(a)
	}
}

func (s *stepSaver) flushOutput() {
	s.mu.Lock()
	every := s.interval
	if s.buf.Len() > slowSaveAfter {
		every *= slowSaveFactor
	}
	// Half an interval of slack: ticks and saves never line up exactly.
	if !s.dirty || time.Since(s.lastSave) < every-s.interval/2 {
		s.mu.Unlock()
		return
	}
	// strings.Builder never rewrites written bytes, so the snapshot stays
	// valid while the stream keeps appending.
	snapshot := s.buf.String()
	s.dirty = false
	s.lastSave = time.Now()
	s.mu.Unlock()
	s.saveOutput(snapshot)
}
