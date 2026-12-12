package store

import (
	"context"
	"testing"
	"time"
)

// TestUsageSince checks that step and chat usage is summed per model and
// batch flag from the given time on, child-run steps once each (issue #67).
func TestUsageSince(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "One", AgentID: aid, PromptTemplate: "x"}, {Name: "Two", AgentID: aid, PromptTemplate: "x", Batch: true}})
	runID, _ := s.CreateRun(ctx, wfID, "manual", "x")
	steps, _ := s.ListRunSteps(ctx, runID)
	for i, st := range steps {
		_ = s.StartRunStep(ctx, st.ID, "p")
		_ = s.FinishRunStep(ctx, runID, st.ID, StepResult{Status: StepSucceeded, Output: "o", ServedModel: "claude-opus-5-5",
			InputTokens: int64(10 * (i + 1)), CacheReadTokens: 5, CacheWriteTokens: 3, OutputTokens: 7})
	}
	chatID, _ := s.CreateChat(ctx, pid, "claude-haiku-5-5")
	_, replyID, _ := s.AddChatTurn(ctx, chatID, pid, "claude-haiku-5-5", "hi")
	m, _ := s.GetChatMessage(ctx, replyID)
	m.Status, m.Content, m.InputTokens, m.OutputTokens = "done", "hello", 100, 50
	if err := s.FinishChatMessage(ctx, m); err != nil {
		t.Fatal(err)
	}

	usage, err := s.UsageSince(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]ModelUsage{
		"claude-haiku-5-5/false": {Input: 100, Output: 50},
		"claude-opus-5-5/false":  {Input: 10, CacheRead: 5, CacheWrite: 3, Output: 7},
		"claude-opus-5-5/true":   {Input: 20, CacheRead: 5, CacheWrite: 3, Output: 7},
	}
	if len(usage) != len(want) {
		t.Fatalf("usage %+v", usage)
	}
	for _, u := range usage {
		key := u.Model + "/false"
		if u.Batch {
			key = u.Model + "/true"
		}
		w := want[key]
		if u.Input != w.Input || u.CacheRead != w.CacheRead || u.CacheWrite != w.CacheWrite || u.Output != w.Output {
			t.Errorf("%s: %+v, want %+v", key, u, w)
		}
	}
	if later, _ := s.UsageSince(ctx, time.Now().Add(time.Hour)); len(later) != 0 {
		t.Fatalf("future cut-off still counts usage: %+v", later)
	}
}
