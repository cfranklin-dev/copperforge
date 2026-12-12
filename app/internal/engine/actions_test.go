package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestActionSummaries checks that "[action]" lines are stored as the step's
// action summaries and kept out of what later steps receive, and that a tool
// call made without one records the tool's own summary (issue #62).
func TestActionSummaries(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Plain", PromptTemplate: "plain"},
		{Name: "Tooled", PromptTemplate: "tooled {{step \"Plain\"}}", RepoAccess: store.RepoRead},
	})
	h.engine.opts.Workspaces = &fakeWorkspaces{ws: &fakeWS{files: map[string]string{"main.go": "package main\n"}}}
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.Prompt == "plain" {
			return llm.Result{Text: "[action] Drafting the answer.\nThe answer.", StopReason: "end_turn"}, nil
		}
		if req.OnProgress == nil {
			t.Error("tool step has no progress callback")
		} else {
			// A progress note announces the second call (models with ProgressUpdates).
			defer func() {
				req.OnProgress("Checking the tests next.")
				req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"main.go"}`)})
			}()
		}
		r := req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"main.go"}`)})
		return llm.Result{Text: "[action] Writing the report.\nReport on " + r.Summary, FinalText: "[action] Writing the report.\nReport.",
			StopReason: "end_turn", ToolCalls: 1}, nil
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)

	steps := h.steps(id)
	if steps[0].Actions != "Drafting the answer." || steps[0].Passed() != "The answer." {
		t.Fatalf("plain step: actions %q, passed %q", steps[0].Actions, steps[0].Passed())
	}
	lines := strings.Split(steps[1].Actions, "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "main.go") || lines[1] != "Checking the tests next." || lines[2] != "Writing the report." {
		t.Fatalf("tooled step actions %q", steps[1].Actions)
	}
	// Issue #160: the tool name is recorded for the ticket pages' phase.
	if steps[1].LastTool != repotools.ReadFile || steps[0].LastTool != "" {
		t.Fatalf("last tools %q %q", steps[0].LastTool, steps[1].LastTool)
	}
	if steps[1].LatestAction() != "Writing the report." || steps[1].Passed() != "Report." {
		t.Fatalf("latest %q, passed %q", steps[1].LatestAction(), steps[1].Passed())
	}
	if calls := h.fake.Calls(); !strings.Contains(calls[1].Prompt, "The answer.") || strings.Contains(calls[1].Prompt, prompt.ActionPrefix) {
		t.Fatalf("next step prompt %q", calls[1].Prompt)
	}
	if !strings.Contains(prompt.Base("core"), prompt.ActionPrefix) {
		t.Fatal("base prompt does not ask for action summaries")
	}
}

// TestActionEventsLive checks that action summaries reach the run's live
// subscribers as action events, followed by WritingActivity once a long
// stretch of text follows the last summary (issue #158).
func TestActionEventsLive(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Only", PromptTemplate: "go"}})
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "[action] Reading the code.\n" + strings.Repeat("word ", 60), StopReason: "end_turn"}, nil
	}
	id := h.enqueue("x")
	sub := h.engine.Broker().Subscribe(id)
	defer sub.Close()
	h.start()
	h.waitStatus(id, store.RunSucceeded)
	var acts []string
	for {
		select {
		case ev := <-sub.C:
			if ev.Type == EventAction {
				acts = append(acts, ev.Text)
			}
			continue
		default:
		}
		break
	}
	if len(acts) != 2 || acts[0] != "Reading the code." || acts[1] != WritingActivity {
		t.Fatalf("action events %q", acts)
	}
}

// TestBlockStartActivityLive covers issue #156: thinking and a tool call
// the model has not announced show as live activity as soon as their blocks
// start, before any text streams, while an announced tool call keeps the
// model's own summary. None of it is stored as an action summary.
func TestBlockStartActivityLive(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Only", PromptTemplate: "go", RepoAccess: store.RepoRead}})
	h.engine.opts.Workspaces = &fakeWorkspaces{ws: &fakeWS{files: map[string]string{"main.go": "package main\n"}}}
	var sub *Subscription
	next := func() []string { // the action events published so far
		var acts []string
		for {
			select {
			case ev := <-sub.C:
				if ev.Type == EventAction {
					acts = append(acts, ev.Text)
				}
				continue
			default:
			}
			return acts
		}
	}
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.OnBlockStart == nil {
			t.Fatal("no block start callback")
		}
		req.OnBlockStart(llm.BlockThinking, "")
		req.OnBlockStart(llm.BlockToolUse, repotools.ReadFile)
		if got := next(); len(got) != 2 || got[0] != ThinkingActivity || got[1] != "Preparing read_file…" {
			t.Errorf("before the first tool: %q", got)
		}
		req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"main.go"}`)})
		req.OnProgress("[action] Reading it again.")
		req.OnBlockStart(llm.BlockToolUse, repotools.ReadFile)
		if got := next(); len(got) != 2 || !strings.Contains(got[0], "main.go") || got[1] != "Reading it again." {
			t.Errorf("announced tool: %q", got)
		}
		return llm.Result{Text: "Done.", StopReason: "end_turn"}, nil
	}
	id := h.enqueue("x")
	sub = h.engine.Broker().Subscribe(id)
	defer sub.Close()
	h.start()
	h.waitStatus(id, store.RunSucceeded)
	if acts := h.steps(id)[0].Actions; strings.Contains(acts, "Thinking") || strings.Contains(acts, "Preparing") {
		t.Fatalf("live activity stored: %q", acts)
	}
}
