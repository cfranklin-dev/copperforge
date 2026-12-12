package engine

import (
	"log/slog"
	"time"

	"copperforge/internal/llm"
)

// stepTiming is where the wait before a step's first output goes (issue
// #156). Every field counts from the start of the step's setup.
type stepTiming struct {
	setup     time.Duration // prompt, dev node and template sessions, ticket images, spend caps loaded
	count     time.Duration // the token-counting call of a spend-capped step (0 without caps)
	workspace time.Duration // opening the repository workspace (a git fetch on a run's first step)
	request   time.Duration // everything before the first API request
}

// log writes one "step timing" line. The first_* values are milliseconds
// from the start of the step's setup to the first stream event, content
// block and text delta of the generation, or -1 when there was none; a
// text delta reaches the run page's stream at once.
func (t stepTiming) log(log *slog.Logger, step string, g llm.Timing) {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	at := func(d time.Duration) int64 {
		if d == 0 {
			return -1
		}
		return ms(t.request + d)
	}
	log.Info("step timing", "step", step,
		"setup_ms", ms(t.setup), "count_tokens_ms", ms(t.count), "workspace_ms", ms(t.workspace),
		"request_ms", ms(t.request), "first_event_ms", at(g.FirstEvent), "first_block_ms", at(g.FirstBlock),
		"first_text_ms", at(g.FirstText), "requests", g.Requests)
}
