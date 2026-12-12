package engine

import (
	"strings"
	"sync"
)

// Event types published for a run.
const (
	EventDelta  = "delta"  // Text holds new output for StepID
	EventStatus = "status" // run or step status changed; clients re-render
	EventDone   = "done"   // run reached a terminal state
	// EventAction: Text is StepID's latest activity, a one-line action
	// summary or WritingActivity (issue #158).
	EventAction = "action"
)

// WritingActivity is the live activity of a step that has streamed more than
// writingAfter bytes of text since its last action summary.
const WritingActivity = "Writing reply…"

const writingAfter = 200

// ThinkingActivity and ToolActivity are the live activity of a step while
// the model thinks or writes a tool call's input (issue #156): stretches
// that stream no text. ToolActivity takes the tool's name.
const (
	ThinkingActivity = "Thinking…"
	ToolActivity     = "Preparing %s…"
)

// Event is a live update for one run.
type Event struct {
	Type   string
	StepID int64
	Text   string
}

// Broker fans out run events to subscribers (SSE connections) and keeps the
// live output of running steps so late subscribers can catch up.
type Broker struct {
	mu   sync.Mutex
	subs map[int64]map[*Subscription]struct{}
	live map[int64]*liveStep // by run ID
}

type liveStep struct {
	stepID int64
	text   strings.Builder
}

// NewBroker returns an empty broker.
func NewBroker() *Broker {
	return &Broker{subs: map[int64]map[*Subscription]struct{}{}, live: map[int64]*liveStep{}}
}

// Subscription receives one run's events. A slow subscriber whose buffer is
// full loses events; Dropped then reports true until the next Snapshot,
// which resynchronises it (issue #83).
type Subscription struct {
	// C delivers the events.
	C <-chan Event

	b       *Broker
	runID   int64
	ch      chan Event
	dropped bool // guarded by b.mu
}

// Subscribe registers for a run's events. Call Close to unsubscribe.
func (b *Broker) Subscribe(runID int64) *Subscription {
	ch := make(chan Event, 512)
	sub := &Subscription{C: ch, b: b, runID: runID, ch: ch}
	b.mu.Lock()
	if b.subs[runID] == nil {
		b.subs[runID] = map[*Subscription]struct{}{}
	}
	b.subs[runID][sub] = struct{}{}
	b.mu.Unlock()
	return sub
}

// Close unsubscribes.
func (s *Subscription) Close() {
	b := s.b
	b.mu.Lock()
	delete(b.subs[s.runID], s)
	if len(b.subs[s.runID]) == 0 {
		delete(b.subs, s.runID)
	}
	b.mu.Unlock()
}

// Dropped reports whether events were dropped for this subscriber since it
// subscribed or since the last Snapshot.
func (s *Subscription) Dropped() bool {
	s.b.mu.Lock()
	defer s.b.mu.Unlock()
	return s.dropped
}

// Snapshot atomically returns the text of the run's live step (ok is false
// when no step is streaming) and the events queued for this subscriber that
// the text does not already contain, in order, and clears the dropped flag.
// Queued deltas of the live step are discarded, so writing the text followed
// by pending never duplicates output.
func (s *Subscription) Snapshot() (stepID int64, text string, ok bool, pending []Event) {
	b := s.b
	b.mu.Lock()
	defer b.mu.Unlock()
	s.dropped = false
	l := b.live[s.runID]
	if l != nil {
		stepID, text, ok = l.stepID, l.text.String(), true
	}
	for {
		select {
		case ev := <-s.ch:
			// appendDelta writes the live text and publishes under b.mu,
			// so every queued delta of the live step is already in text.
			if ok && ev.Type == EventDelta && ev.StepID == stepID {
				continue
			}
			pending = append(pending, ev)
		default:
			return stepID, text, ok, pending
		}
	}
}

// Live returns the step currently streaming for a run and its text so far.
func (b *Broker) Live(runID int64) (stepID int64, text string, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.live[runID]
	if l == nil {
		return 0, "", false
	}
	return l.stepID, l.text.String(), true
}

// LiveText returns the streamed text for a specific step, if it is live.
func (b *Broker) LiveText(runID, stepID int64) (string, bool) {
	id, text, ok := b.Live(runID)
	if !ok || id != stepID {
		return "", false
	}
	return text, true
}

func (b *Broker) startStep(runID, stepID int64) {
	b.mu.Lock()
	b.live[runID] = &liveStep{stepID: stepID}
	b.mu.Unlock()
}

func (b *Broker) endStep(runID int64) {
	b.mu.Lock()
	delete(b.live, runID)
	b.mu.Unlock()
}

// appendDelta records streamed text and publishes it.
func (b *Broker) appendDelta(runID, stepID int64, text string) {
	b.mu.Lock()
	if l := b.live[runID]; l != nil && l.stepID == stepID {
		l.text.WriteString(text)
	}
	b.publishLocked(runID, Event{Type: EventDelta, StepID: stepID, Text: text})
	b.mu.Unlock()
}

// Publish sends an event to every subscriber of the run.
func (b *Broker) Publish(runID int64, ev Event) {
	b.mu.Lock()
	b.publishLocked(runID, ev)
	b.mu.Unlock()
}

func (b *Broker) publishLocked(runID int64, ev Event) {
	for sub := range b.subs[runID] {
		select {
		case sub.ch <- ev:
		default:
			// Slow subscriber: drop the event and flag it; the SSE handler
			// then resynchronises with a Snapshot (issue #83).
			sub.dropped = true
		}
	}
}

// StartLive, AppendLive and EndLive let other streams reuse the broker
// with their own IDs (a second Broker; deployments, issue #111): text
// appended between StartLive and EndLive is kept for late subscribers'
// snapshots and published as EventDelta.
func (b *Broker) StartLive(id, stepID int64) { b.startStep(id, stepID) }

// AppendLive records text of the live stream and publishes it.
func (b *Broker) AppendLive(id, stepID int64, text string) { b.appendDelta(id, stepID, text) }

// EndLive forgets the live stream's text.
func (b *Broker) EndLive(id int64) { b.endStep(id) }
