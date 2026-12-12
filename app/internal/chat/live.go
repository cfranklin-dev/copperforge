package chat

import (
	"strings"
	"sync"
)

// Event types published for a streaming reply.
const (
	EventDelta = "delta" // Text holds new output
	EventDone  = "done"  // the reply finished (successfully or not)
)

// Event is a live update for one assistant message.
type Event struct {
	Type string
	Text string
}

// Live tracks replies that are being generated, keyed by message ID, and
// fans their deltas out to subscribers (SSE connections).
type Live struct {
	mu      sync.Mutex
	streams map[int64]*stream
}

type stream struct {
	text strings.Builder
	subs map[chan Event]struct{}
}

// NewLive returns an empty live buffer.
func NewLive() *Live { return &Live{streams: map[int64]*stream{}} }

// Start registers a reply as streaming. It reports false if it already is.
func (l *Live) Start(id int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.streams[id]; ok {
		return false
	}
	l.streams[id] = &stream{subs: map[chan Event]struct{}{}}
	return true
}

// Append records streamed text and publishes it.
func (l *Live) Append(id int64, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.streams[id]
	if st == nil {
		return
	}
	st.text.WriteString(text)
	for ch := range st.subs {
		select {
		case ch <- Event{Type: EventDelta, Text: text}:
		default:
			// Slow subscriber: drop. Periodic snapshots heal the gap.
		}
	}
}

// Finish publishes done to every subscriber and forgets the reply.
func (l *Live) Finish(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.streams[id]
	if st == nil {
		return
	}
	for ch := range st.subs {
		close(ch) // a closed channel means done; never dropped
	}
	delete(l.streams, id)
}

// Snapshot returns the text streamed so far, if the reply is live.
func (l *Live) Snapshot(id int64) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.streams[id]
	if st == nil {
		return "", false
	}
	return st.text.String(), true
}

// Subscribe atomically returns the text so far and a channel of further
// deltas, which is closed when the reply finishes. ok is false if the reply
// is not live. Call unsubscribe when done.
func (l *Live) Subscribe(id int64) (snapshot string, events <-chan Event, unsubscribe func(), ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.streams[id]
	if st == nil {
		return "", nil, func() {}, false
	}
	ch := make(chan Event, 512)
	st.subs[ch] = struct{}{}
	return st.text.String(), ch, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if cur := l.streams[id]; cur == st {
			delete(st.subs, ch)
		}
	}, true
}
