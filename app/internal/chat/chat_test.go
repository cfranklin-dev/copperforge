package chat

import (
	"strings"
	"testing"
	"time"

	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// TestPersona checks issue #52: chat models get a short Copperforge persona
// with the date, not a claude.ai consumer prompt.
func TestPersona(t *testing.T) {
	now := time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	for _, m := range Models {
		p, err := BasePrompt(m.ID, now)
		if err != nil {
			t.Fatalf("%s: %v", m.ID, err)
		}
		if !strings.HasPrefix(p, "You are "+m.DisplayName+", made by Anthropic") || !strings.Contains(p, "Friday, November 20, 2026") {
			t.Errorf("%s: persona %q", m.ID, p)
		}
		if len(p) > 2000 || strings.Contains(p, "claude_behavior") {
			t.Errorf("%s: persona too long or a consumer prompt", m.ID)
		}
	}
	if _, err := BasePrompt("claude-custom-1", now); err == nil {
		t.Error("model outside the chat list accepted")
	}
	if !strings.HasPrefix(CachePrefix(nil), "# System Prompt") || CachePrefix(&store.Agent{SkipBasePrompt: true}) != "" {
		t.Error("cache prefix wrong")
	}
}

func TestSystemPromptContext(t *testing.T) {
	now := time.Now()
	p, err := SystemPrompt(DefaultModel, now, nil, nil)
	if err != nil || !strings.Contains(p, "No project is selected") || !strings.HasSuffix(p, "</deployment_context>") {
		t.Fatalf("no-project prompt: %v", err)
	}
	proj := &store.Project{Name: "Shop", RepoURL: "https://git.example.com/shop.git", DefaultBranch: "main", Context: "Go + SQLite"}
	p, err = SystemPrompt(DefaultModel, now, proj, []Workflow{{Name: "Review", Steps: []string{"Plan (agent Planner)"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Name: Shop", "Go + SQLite", "- Review", "1. Plan (agent Planner)"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestLive(t *testing.T) {
	l := NewLive()
	if !l.Start(1) || l.Start(1) {
		t.Fatal("Start should succeed once")
	}
	l.Append(1, "Hello")
	snap, events, unsub, ok := l.Subscribe(1)
	defer unsub()
	if !ok || snap != "Hello" {
		t.Fatalf("subscribe: %q %v", snap, ok)
	}
	l.Append(1, " world")
	if ev := <-events; ev.Text != " world" {
		t.Fatalf("delta %q", ev.Text)
	}
	l.Finish(1)
	if _, open := <-events; open {
		t.Fatal("channel not closed on finish")
	}
	if _, _, _, ok := l.Subscribe(1); ok {
		t.Fatal("finished reply still live")
	}
}

// TestAgentSystemPrompt checks issue #37: an agent's system prompt replaces
// the claude.ai one, and the deployment and project context still follow.
func TestAgentSystemPrompt(t *testing.T) {
	proj := &store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go + SQLite"}
	a := store.Agent{Name: "Reviewer", Role: "Code reviewer", SystemPrompt: "You review code."}
	p := AgentSystemPrompt(a, proj, nil)
	for _, want := range []string{"You review code.\n\n<deployment_context>", `Copperforge agent "Reviewer" (Code reviewer)`, "Go + SQLite", "</project>"} {
		if !strings.Contains(p, want) {
			t.Errorf("agent prompt missing %q", want)
		}
	}
	// Issue #40: the implicit base comes first; the agent's prompt fills its
	// additional-requirements section.
	pre := basePrefix()
	if !strings.HasPrefix(p, pre+"You review code.\n") {
		t.Errorf("agent prompt does not start from the base: %.200s", p)
	}
	if strings.Contains(p, "claude.ai") || strings.Contains(p, "<claude_behavior>") || !strings.HasSuffix(p, "</deployment_context>") {
		t.Errorf("agent prompt: %s", p)
	}
	if p := AgentSystemPrompt(store.Agent{Name: "Bare", Role: "Helper."}, nil, nil); !strings.HasPrefix(p, pre+"You are Bare: Helper.\n") ||
		!strings.Contains(p, "No project is selected") {
		t.Errorf("prompt for an agent without a system prompt: %.200s", p)
	}
	// An agent can opt out of the base prompt (issue #44).
	if p := AgentSystemPrompt(store.Agent{Name: "Raw", SystemPrompt: "Only me.", SkipBasePrompt: true}, nil, nil); !strings.HasPrefix(p, "Only me.\n") ||
		strings.Contains(p, pre) || !strings.HasSuffix(p, "</deployment_context>") {
		t.Errorf("prompt for an agent without the base: %.200s", p)
	}
}

// basePrefix is the implicit base prompt up to its additional-requirements
// placeholder, which ends it (issue #40).
func basePrefix() string {
	return strings.TrimSuffix(prompt.WithBase("X"), "X")
}
