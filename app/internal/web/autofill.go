package web

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"time"

	"copperforge/internal/llm"
)

// Background autofills of settings forms by Claude (issues #98 and #115;
// only the deployment settings autofill remains since issue #128).

// autofillState is the state of an autofill, shown above the form.
type autofillState struct {
	Running bool   // Claude is still working; the tab polls
	Done    bool   // the form holds Claude's suggestion
	Notes   string // Claude's caveats
	Error   string // why there is no suggestion
}

// autofillJob is one project's autofill (of the deployment settings, issue #115;
// T is the suggestion). It
// runs in the background (a model call can outlast a reverse proxy's read
// timeout) and is kept in memory until the tab shows its result once.
type autofillJob[T any] struct {
	form    url.Values // the form as posted: the base of the result
	done    bool
	sug     T
	failure string
}

// autofillJobs holds the autofills of one kind by project ID.
type autofillJobs[T any] struct {
	mu   sync.Mutex
	jobs map[int64]*autofillJob[T]
}

// start registers a new job for a project unless one is running.
func (a *autofillJobs[T]) start(id int64, form url.Values) (*autofillJob[T], bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if j := a.jobs[id]; j != nil && !j.done {
		return j, false
	}
	if a.jobs == nil {
		a.jobs = map[int64]*autofillJob[T]{}
	}
	j := &autofillJob[T]{form: form}
	a.jobs[id] = j
	return j, true
}

// finish records a job's outcome.
func (a *autofillJobs[T]) finish(j *autofillJob[T], sug T, failure string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	j.done, j.sug, j.failure = true, sug, failure
}

// take returns a project's job: a running one stays, a finished one is
// removed (its result is shown once).
func (a *autofillJobs[T]) take(id int64) (job autofillJob[T], ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.jobs[id]
	if j == nil {
		return autofillJob[T]{}, false
	}
	if j.done {
		delete(a.jobs, id)
	}
	return *j, true
}

// running reports whether a project's autofill is still running.
func (a *autofillJobs[T]) running(id int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.jobs[id]
	return j != nil && !j.done
}

// autofillFailure checks an autofill reply's error and stop reason before
// its text is used; "" means the text can be parsed.
func autofillFailure(ctx context.Context, res llm.Result, err error, timeout time.Duration, maxTokens int64) string {
	switch {
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "timed out after " + timeout.String()
	case err != nil && ctx.Err() != nil:
		return "interrupted"
	case err != nil:
		return llm.Describe(err)
	case res.StopReason == "refusal":
		msg := "the model declined to suggest settings"
		if res.RefusalExplanation != "" {
			msg += ": " + res.RefusalExplanation
		}
		return msg
	case res.StopReason == "max_tokens":
		return fmt.Sprintf("the reply hit the %d-token limit and was cut off", maxTokens)
	case res.StopReason == "model_context_window_exceeded":
		return "the repository material is too large for the model's context window"
	}
	return ""
}

// peek returns a project's job and keeps it.
func (a *autofillJobs[T]) peek(id int64) (job autofillJob[T], ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	j := a.jobs[id]
	if j == nil {
		return autofillJob[T]{}, false
	}
	return *j, true
}

// drop forgets a project's finished job.
func (a *autofillJobs[T]) drop(id int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if j := a.jobs[id]; j != nil && j.done {
		delete(a.jobs, id)
	}
}
