package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

func TestChatEstimate(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go monolith"})
	if !strings.Contains(a.get("/chat").Body.String(), `hx-post="/chat/estimate"`) {
		t.Fatal("chat page has no estimate")
	}
	e.fake.Count = func(_ context.Context, req llm.Request) (int64, error) { return 1234, nil }
	rec := a.post("/chat/estimate", url.Values{"model": {"claude-opus-5-5"}, "project_id": {itoa(pid)}, "message": {"Draft text"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "1,234 input tokens") {
		t.Fatalf("estimate: %d %s", rec.Code, rec.Body)
	}
	req := e.fake.Counted[0]
	if req.Model.ID != "claude-opus-5-5" || !strings.Contains(req.System, "Name: Shop") || len(req.Messages) != 1 ||
		req.Messages[0].Text != "Draft text" || len(req.Tools) == 0 {
		t.Fatalf("counted request: %+v", req)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatal("an estimate must not generate")
	}
	// With history: the draft is appended after the stored turns.
	if rec := a.post("/chat", url.Values{"model": {"claude-haiku-5-5"}, "message": {"First"}}); rec.Code != http.StatusOK {
		t.Fatalf("send: %d", rec.Code)
	}
	e.waitReply(lastReply(t, e.store).ID)
	c, _ := e.store.LatestChat(ctx)
	a.post("/chat/estimate", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-haiku-5-5"}, "message": {"Second"}})
	if req := e.fake.Counted[1]; len(req.Messages) != 3 || req.Messages[2].Text != "Second" || req.Model.ID != "claude-haiku-5-5" {
		t.Fatalf("history estimate: %+v", req.Messages)
	}
	// Without a draft (page load, after a reply) the count still ends on a
	// user turn.
	a.post("/chat/estimate", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-haiku-5-5"}})
	if req := e.fake.Counted[2]; len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || req.Messages[2].Role != "user" {
		t.Fatalf("empty-draft estimate: %+v", req.Messages)
	}
	// Errors degrade to a short notice.
	e.fake.Count = func(context.Context, llm.Request) (int64, error) { return 0, errors.New("boom") }
	rec = a.post("/chat/estimate", url.Values{"model": {"claude-opus-5-5"}, "message": {"x"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Token estimate unavailable") {
		t.Fatalf("failed estimate: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post("/chat/estimate", url.Values{"model": {"nope"}}); !strings.Contains(rec.Body.String(), "unavailable") {
		t.Fatalf("bad model: %s", rec.Body)
	}
}

func TestChatEstimateNeedsKey(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if strings.Contains(a.get("/chat").Body.String(), `hx-post="/chat/estimate"`) {
		t.Error("estimate offered without an API key")
	}
	rec := a.post("/chat/estimate", url.Values{"model": {"claude-opus-5-5"}, "message": {"x"}})
	if !strings.Contains(rec.Body.String(), "unavailable") || len(e.fake.Counted) != 0 {
		t.Fatalf("estimate without key: %s", rec.Body)
	}
}

func TestWorkflowEstimate(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go monolith"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 8000, SystemPrompt: "sys"})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Flow"}, []store.Step{
		{Name: "Plan", AgentID: aid, PromptTemplate: "Plan {{.Input}} in {{.Vars.lang}}"},
		{Name: "Build", AgentID: aid, PromptTemplate: `Build {{step "Plan"}}`, RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateVariable(ctx, store.Variable{WorkflowID: wid, Name: "lang", Default: "Go", Choices: []string{"Go", "Rust"}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(a.get("/workflows/"+itoa(wid)).Body.String(), `hx-post="/workflows/`+itoa(wid)+`/estimate"`) {
		t.Fatal("no estimate button")
	}
	e.fake.Count = func(_ context.Context, req llm.Request) (int64, error) {
		if len(req.Tools) > 0 {
			return 3000, nil
		}
		return 1000, nil
	}
	rec := a.post("/workflows/"+itoa(wid)+"/estimate", url.Values{"input": {"search"}, "var.lang": {"Rust"}})
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "4,000") || !strings.Contains(body, "16,000") ||
		!strings.Contains(body, "commit step, no model call") || !strings.Contains(body, "earlier outputs not included") {
		t.Fatalf("estimate: %d %s", rec.Code, body)
	}
	if len(e.fake.Counted) != 2 {
		t.Fatalf("counted %d requests", len(e.fake.Counted))
	}
	plan, build := e.fake.Counted[0], e.fake.Counted[1]
	if plan.Prompt != "Plan search in Rust" || !strings.Contains(plan.System, "sys") || !strings.Contains(plan.System, "Go monolith") || len(plan.Tools) != 0 {
		t.Fatalf("plan request: %+v", plan)
	}
	if build.Prompt != "Build" || len(build.Tools) == 0 {
		t.Fatalf("build request: %+v", build)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatal("an estimate must not generate")
	}
	rec = a.post("/workflows/"+itoa(wid)+"/estimate", url.Values{"var.lang": {"COBOL"}})
	if !strings.Contains(rec.Body.String(), "field-error") || len(e.fake.Counted) != 2 {
		t.Fatalf("bad variable: %s", rec.Body)
	}
}
