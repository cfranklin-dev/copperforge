package engine

import (
	"strings"
	"testing"
)

// TestBrokerDropFlagAndSnapshot checks that a subscriber whose buffer
// overflows is flagged, and that Snapshot returns the full live text plus
// only the queued events the text does not contain (issue #83).
func TestBrokerDropFlagAndSnapshot(t *testing.T) {
	b := NewBroker()
	sub := b.Subscribe(1)
	defer sub.Close()
	b.startStep(1, 10)
	for i := 0; i < 5; i++ {
		b.appendDelta(1, 10, "a")
	}
	if sub.Dropped() {
		t.Fatal("dropped flag set without a drop")
	}
	for i := 0; i < 600; i++ {
		b.appendDelta(1, 10, "a")
	}
	if !sub.Dropped() {
		t.Fatal("overflow not flagged")
	}
	stepID, text, ok, pending := sub.Snapshot()
	if !ok || stepID != 10 || text != strings.Repeat("a", 605) || len(pending) != 0 {
		t.Fatalf("snapshot: step %d ok %v, %d bytes, %d pending", stepID, ok, len(text), len(pending))
	}
	if sub.Dropped() {
		t.Fatal("snapshot did not clear the dropped flag")
	}

	// Deltas after the snapshot, and non-delta events, stay queued in order.
	b.appendDelta(1, 9, "old") // a step that is no longer live
	b.Publish(1, Event{Type: EventStatus})
	_, text, _, pending = sub.Snapshot()
	if text != strings.Repeat("a", 605) || len(pending) != 2 || pending[0].StepID != 9 || pending[1].Type != EventStatus {
		t.Fatalf("pending %+v", pending)
	}

	// Another subscriber of the same run is unaffected by this one's drops.
	other := b.Subscribe(1)
	defer other.Close()
	b.appendDelta(1, 10, "b")
	if other.Dropped() || sub.Dropped() {
		t.Fatal("flag set without a drop")
	}

	b.endStep(1)
	if _, _, ok, pending := sub.Snapshot(); ok || len(pending) != 1 || pending[0].Text != "b" {
		t.Fatalf("after the step ended: ok %v pending %+v", ok, pending)
	}
}
