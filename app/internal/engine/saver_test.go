package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

type saveLog struct {
	mu      sync.Mutex
	outputs []string
	actions []string
}

func (l *saveLog) output(s string) { l.mu.Lock(); l.outputs = append(l.outputs, s); l.mu.Unlock() }
func (l *saveLog) action(s string) { l.mu.Lock(); l.actions = append(l.actions, s); l.mu.Unlock() }
func (l *saveLog) counts() (int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.outputs), len(l.actions)
}

// TestStepSaverBoundsSaves checks that the number of partial-output saves
// depends on time, not on the number of deltas, and that nothing is saved
// while the output is unchanged (issue #82).
func TestStepSaverBoundsSaves(t *testing.T) {
	var log saveLog
	const interval = 20 * time.Millisecond
	s := newStepSaver(interval, log.output, log.action)
	s.start()
	begin := time.Now()
	for i := 0; i < 50_000; i++ {
		s.append("x")
		if i%5000 == 0 {
			time.Sleep(interval / 2)
		}
	}
	elapsed := time.Since(begin)
	time.Sleep(3 * interval)
	saves, _ := log.counts()
	if max := int(elapsed/interval) + 2; saves == 0 || saves > max {
		t.Fatalf("%d saves for 50000 deltas in %v (want 1..%d)", saves, elapsed, max)
	}
	// Idle: no further saves.
	time.Sleep(5 * interval)
	if again, _ := log.counts(); again != saves {
		t.Fatalf("saved %d times while idle", again-saves)
	}
	s.close()
	if last := log.outputs[len(log.outputs)-1]; last != strings.Repeat("x", 50_000) || s.output() != last {
		t.Fatalf("last save has %d bytes, output %d", len(last), len(s.output()))
	}
}

// TestStepSaverSlowsDownForLargeOutput checks that a large output is saved
// less often than every interval.
func TestStepSaverSlowsDownForLargeOutput(t *testing.T) {
	var log saveLog
	const interval = 10 * time.Millisecond
	s := newStepSaver(interval, log.output, log.action)
	s.append(strings.Repeat("y", slowSaveAfter+1))
	s.start()
	deadline := time.Now().Add(30 * interval)
	for time.Now().Before(deadline) {
		s.append("y")
		time.Sleep(interval / 4)
	}
	s.close()
	if saves, _ := log.counts(); saves == 0 || saves > 30/slowSaveFactor+1 {
		t.Fatalf("%d saves of a large output over 30 intervals", saves)
	}
}

// TestStepSaverWritesActionsInOrder checks that action summaries are written
// promptly (without waiting for a tick), in order, and that close flushes
// the rest.
func TestStepSaverWritesActionsInOrder(t *testing.T) {
	var log saveLog
	s := newStepSaver(time.Hour, log.output, log.action)
	s.start()
	s.action("one")
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, n := log.counts(); n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("action not written before the first tick")
		}
		time.Sleep(time.Millisecond)
	}
	s.action("two")
	s.action("three")
	s.close()
	if strings.Join(log.actions, ",") != "one,two,three" {
		t.Fatalf("actions %q", log.actions)
	}
	if saves, _ := log.counts(); saves != 0 {
		t.Fatalf("close saved the output %d times", saves)
	}

	// A saver that never started still writes queued actions on close.
	var unstarted saveLog
	u := newStepSaver(time.Hour, unstarted.output, unstarted.action)
	u.action("early")
	u.close()
	if len(unstarted.actions) != 1 {
		t.Fatalf("unstarted saver actions %q", unstarted.actions)
	}
}

// TestLongStreamKeepsFullOutput streams many deltas through a run and checks
// the stored output is complete and the action summaries are recorded.
func TestLongStreamKeepsFullOutput(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Long", PromptTemplate: "long"}})
	text := "[action] Writing a long answer.\n" + strings.Repeat("word ", 20_000)
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: text, StopReason: "end_turn"}, nil
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)
	st := h.steps(id)[0]
	if st.Output != text {
		t.Fatalf("output has %d bytes, want %d", len(st.Output), len(text))
	}
	if st.Actions != "Writing a long answer." {
		t.Fatalf("actions %q", st.Actions)
	}
}
