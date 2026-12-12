package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestChatWithAgent covers issue #37: an agent marked "Available in chat"
// is offered on the chat page and replies, about any project, with its own
// model, effort, output limit and system prompt plus the project context.
func TestChatWithAgent(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go monolith"})
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Blog", DefaultBranch: "main", Context: "Static site"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Reviewer", Role: "Code reviewer", Model: "claude-sonnet-5-5",
		Effort: "medium", MaxTokens: 8000, SystemPrompt: "You review code harshly."})
	agentOpt := "agent:" + itoa(aid)

	// Off by default: not offered, and refused if posted anyway.
	if page := a.get("/chat").Body.String(); strings.Contains(page, agentOpt) {
		t.Fatal("agent offered before it was enabled for chat")
	}
	if rec := a.post("/chat", url.Values{"model": {agentOpt}, "message": {"hi"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("disabled agent: %d", rec.Code)
	}

	// The agent form turns it on (and shows it on the list).
	v := url.Values{"name": {"Reviewer"}, "role": {"Code reviewer"}, "model": {"claude-sonnet-5-5"}, "effort": {"medium"},
		"max_tokens": {"8000"}, "system_prompt": {"You review code harshly."}, "chat_enabled": {"on"}}
	if rec := a.post("/agents/"+itoa(aid), v); rec.Code != http.StatusSeeOther {
		t.Fatalf("save agent: %d %s", rec.Code, rec.Body)
	}
	if ag, _ := e.store.GetAgent(ctx, aid); !ag.ChatEnabled {
		t.Fatal("chat_enabled not saved")
	}
	if body := a.get("/agents/" + itoa(aid) + "/edit").Body.String(); !strings.Contains(body, `name="chat_enabled" checked`) {
		t.Fatal("edit form does not show the toggle on")
	}
	page := a.get("/chat").Body.String()
	if !strings.Contains(page, `<optgroup label="Agents">`) || !strings.Contains(page, `value="`+agentOpt+`"`) {
		t.Fatalf("chat page does not offer the agent")
	}

	// Talk to it about one project, then another.
	for i, p := range []struct {
		id      int64
		context string
	}{{pid, "Go monolith"}, {other, "Static site"}} {
		rec := a.post("/chat", url.Values{"model": {agentOpt}, "project_id": {itoa(p.id)}, "message": {"Review this"},
			"chat_id": {func() string {
				if c, err := e.store.LatestChat(ctx); err == nil && i > 0 {
					return itoa(c.ID)
				}
				return ""
			}()}})
		if rec.Code != http.StatusOK {
			t.Fatalf("send %d: %d %s", i, rec.Code, rec.Body)
		}
		reply := e.waitReply(lastReply(t, e.store).ID)
		if reply.Status != store.ChatDone || reply.Agent != "Reviewer" || reply.Model != "claude-sonnet-5-5" {
			t.Fatalf("reply %d: %+v", i, reply)
		}
		calls := e.fake.Calls()
		c := calls[len(calls)-1]
		if c.Model.ID != "claude-sonnet-5-5" || c.Effort != "medium" || c.MaxTokens != 8000 {
			t.Fatalf("request %d: model %q effort %q max %d", i, c.Model.ID, c.Effort, c.MaxTokens)
		}
		if !strings.HasPrefix(c.System, basePrefix()+"You review code harshly.") || !strings.Contains(c.System, p.context) ||
			!strings.Contains(c.System, `Copperforge agent "Reviewer"`) || strings.Contains(c.System, "<claude_behavior>") {
			t.Fatalf("system prompt %d: %.300s", i, c.System)
		}
		if len(c.Tools) == 0 {
			t.Fatalf("reply %d has no tools", i)
		}
	}
	chatPage := a.get("/chat").Body.String()
	if !strings.Contains(chatPage, `value="`+agentOpt+`" selected`) || !strings.Contains(chatPage, "Reviewer · claude-sonnet-5-5") {
		t.Fatal("chat page does not keep the agent selected or label its replies")
	}

	// Switching back to a model in the same chat drops the agent.
	c, _ := e.store.LatestChat(ctx)
	if rec := a.post("/chat", url.Values{"model": {"claude-haiku-5-5"}, "chat_id": {itoa(c.ID)}, "message": {"thanks"}}); rec.Code != http.StatusOK {
		t.Fatalf("switch to model: %d", rec.Code)
	}
	if r := e.waitReply(lastReply(t, e.store).ID); r.Agent != "" || r.Model != "claude-haiku-5-5" {
		t.Fatalf("model reply after agent: %+v", r)
	}

	// Turning the toggle off stops replies from an agent chat in progress.
	if rec := a.post("/chat", url.Values{"model": {agentOpt}, "chat_id": {itoa(c.ID)}, "message": {"again"}}); rec.Code != http.StatusOK {
		t.Fatalf("back to agent: %d", rec.Code)
	}
	e.waitReply(lastReply(t, e.store).ID)
	v.Del("chat_enabled")
	if rec := a.post("/agents/"+itoa(aid), v); rec.Code != http.StatusSeeOther {
		t.Fatalf("disable: %d", rec.Code)
	}
	if page := a.get("/chat").Body.String(); strings.Contains(page, agentOpt) {
		t.Fatal("disabled agent still offered")
	}
	if rec := a.post("/chat", url.Values{"model": {agentOpt}, "chat_id": {itoa(c.ID)}, "message": {"more"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("disabled agent in existing chat: %d", rec.Code)
	}
	// A reply queued for the agent before it was turned off fails clearly.
	_, replyID, err := e.store.AddChatTurnAs(ctx, c.ID, 0, store.ChatSpeaker{Model: "claude-sonnet-5-5", AgentID: aid, Agent: "Reviewer"}, "late")
	if err != nil {
		t.Fatal(err)
	}
	n := len(e.fake.Calls())
	e.srv.startReply(c.ID, replyID)
	if r := e.waitReply(replyID); r.Status != store.ChatFailed || !strings.Contains(r.Error, "no longer available") || len(e.fake.Calls()) != n {
		t.Fatalf("reply for a disabled agent: %+v", r)
	}
}
