// Package llmtest provides a scriptable fake llm.Client for tests.
package llmtest

import (
	"context"
	"strings"
	"sync"

	"copperforge/internal/llm"
)

// Fake is an in-memory llm.Client. Respond decides each result; by default
// it echoes "output for: <first line of prompt>".
type Fake struct {
	mu       sync.Mutex
	Requests []llm.Request
	Respond  func(ctx context.Context, req llm.Request) (llm.Result, error)
	Models   []llm.Model
	ModelErr error

	// Count decides CountTokens results; by default it returns the length
	// of the system prompt, prompt and messages in bytes divided by four.
	Count   func(ctx context.Context, req llm.Request) (int64, error)
	Counted []llm.Request
}

// Generate records the request and streams the scripted response word by word.
func (f *Fake) Generate(ctx context.Context, req llm.Request, onDelta func(string)) (llm.Result, error) {
	f.mu.Lock()
	f.Requests = append(f.Requests, req)
	respond := f.Respond
	f.mu.Unlock()

	var res llm.Result
	var err error
	if respond != nil {
		res, err = respond(ctx, req)
	} else {
		first, _, _ := strings.Cut(req.Prompt, "\n")
		res = llm.Result{Text: "output for: " + first, StopReason: "end_turn", ServedModel: req.Model.ID, InputTokens: 10, OutputTokens: 5}
	}
	if err != nil {
		return res, err
	}
	if onDelta != nil {
		for _, w := range strings.SplitAfter(res.Text, " ") {
			if ctx.Err() != nil {
				return llm.Result{}, ctx.Err()
			}
			onDelta(w)
		}
	}
	return res, nil
}

// ListModels returns the configured models or error.
func (f *Fake) ListModels(ctx context.Context) ([]llm.Model, error) {
	return f.Models, f.ModelErr
}

// CountTokens records the request and returns the scripted count.
func (f *Fake) CountTokens(ctx context.Context, req llm.Request) (int64, error) {
	f.mu.Lock()
	f.Counted = append(f.Counted, req)
	count := f.Count
	f.mu.Unlock()
	if count != nil {
		return count(ctx, req)
	}
	n := len(req.System) + len(req.Prompt)
	for _, m := range req.Messages {
		n += len(m.Text)
	}
	return int64(n/4 + 1), nil
}

// Calls returns a copy of the recorded requests.
func (f *Fake) Calls() []llm.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]llm.Request(nil), f.Requests...)
}
