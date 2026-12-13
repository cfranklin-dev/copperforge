package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// waitReply waits for a chat reply to leave the streaming state.
func (e *testEnv) waitReply(id int64) store.ChatMessage {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		m, err := e.store.GetChatMessage(context.Background(), id)
		if err == nil && !m.Streaming() {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("chat message %d still streaming", id)
	return store.ChatMessage{}
}

func lastReply(t *testing.T, st *store.Store) store.ChatMessage {
	t.Helper()
	c, err := st.LatestChat(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := st.ListChatMessages(context.Background(), c.ID)
	if err != nil || len(msgs) == 0 {
		t.Fatalf("messages: %v", err)
	}
	return msgs[len(msgs)-1]
}

func TestChatConversation(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, err := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go monolith"})
	if err != nil {
		t.Fatal(err)
	}

	if dash := a.get("/").Body.String(); strings.Contains(dash, `id="chat"`) || !strings.Contains(dash, `href="/chat"`) {
		t.Error("dashboard should link to the chat page, not embed it")
	}
	page := a.get("/chat").Body.String()
	for _, want := range []string{`id="chat"`, "No conversations yet.", "Claude Opus 5.5", "Claude Sonnet 5.5", "Claude Fable 5.2", "Claude Haiku 5.5", "None (new project)", ">Shop</option>"} {
		if !strings.Contains(page, want) {
			t.Errorf("chat page missing %q", want)
		}
	}
	if strings.Contains(page, "claude-opus-4-8") {
		t.Error("model outside the chat list offered")
	}

	// First message, no project: a chat is created and the reply streams.
	rec := a.post("/chat", url.Values{"model": {"claude-haiku-5-5"}, "project_id": {""}, "message": {"Plan a <new> app"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("send: %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Plan a &lt;new&gt; app") || !strings.Contains(body, `sse-connect="/chat/messages/`) || !strings.Contains(body, `hx-swap-oob="true"`) || !strings.Contains(body, `id="chat-empty"`) ||
		!strings.Contains(body, `sse-swap="delta" hx-target="this"`) {
		t.Fatalf("turn fragment: %s", body)
	}
	first := e.waitReply(lastReply(t, e.store).ID)
	if first.Status != store.ChatDone || first.Content == "" || first.Model != "claude-haiku-5-5" {
		t.Fatalf("reply: %+v", first)
	}
	calls := e.fake.Calls()
	if len(calls) != 1 || calls[0].Model.ID != "claude-haiku-5-5" || calls[0].SystemPrefix != basePrefix() || !calls[0].Compact ||
		!strings.Contains(calls[0].System, "No project is selected") || !strings.HasPrefix(calls[0].System, basePrefix()+"You are Claude Haiku 5.5") {
		t.Fatalf("request: %+v", calls)
	}
	if len(calls[0].Messages) != 1 || calls[0].Messages[0].Text != "Plan a <new> app" {
		t.Fatalf("history: %+v", calls[0].Messages)
	}

	// Second message about the project, on another model, carries the history.
	c, _ := e.store.LatestChat(ctx)
	rec = a.post("/chat", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-opus-5-5"}, "project_id": {itoa(pid)}, "message": {"And now?"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("send 2: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), `id="chat-empty"`) {
		t.Error("later turn tries to remove the empty-state hint again")
	}
	e.waitReply(lastReply(t, e.store).ID)
	calls = e.fake.Calls()
	req := calls[len(calls)-1]
	if req.Model.ID != "claude-opus-5-5" || !strings.Contains(req.System, "Name: Shop") || !strings.Contains(req.System, "Go monolith") {
		t.Fatalf("project context missing: %q", req.System[len(req.System)-500:])
	}
	if len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || req.Messages[2].Text != "And now?" {
		t.Fatalf("history: %+v", req.Messages)
	}

	// The finished message renders, and its event stream just says done.
	reply := lastReply(t, e.store)
	rec = a.get("/chat/messages/" + itoa(reply.ID))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "claude-opus-5-5") {
		t.Fatalf("message fragment: %d %s", rec.Code, rec.Body)
	}
	// It refreshes the conversation list, which now has the chat's title.
	if body := rec.Body.String(); !strings.Contains(body, `id="chat-history" class="chat-history" hx-swap-oob="true"`) ||
		!strings.Contains(body, `href="/chat/`+itoa(c.ID)+`" aria-current="page"`) || !strings.Contains(body, "Plan a &lt;new&gt; app") {
		t.Fatalf("history refresh: %s", body)
	}
	if rec := a.get("/chat/messages/" + itoa(reply.ID) + "/events"); !strings.Contains(rec.Body.String(), "event: done") {
		t.Fatalf("events: %s", rec.Body)
	}
	if page := a.get("/chat").Body.String(); !strings.Contains(page, "And now?") || !strings.Contains(page, `value="`+itoa(pid)+`" selected`) {
		t.Error("chat page does not restore the conversation")
	}

	// New chat starts empty; clicking again reuses the empty chat.
	if rec := a.post("/chat/new", url.Values{"model": {"claude-fable-5-2"}}); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "And now?") {
		t.Fatalf("new chat: %d", rec.Code)
	}
	n1, _ := e.store.LatestChat(ctx)
	a.post("/chat/new", url.Values{"model": {"claude-opus-5-5"}})
	if n2, _ := e.store.LatestChat(ctx); n2.ID != n1.ID || n2.Model != "claude-opus-5-5" || n1.ID == c.ID {
		t.Fatalf("new chat ids: %d %d %d", c.ID, n1.ID, n2.ID)
	}

	// The older conversation stays listed and opens by its URL.
	page = a.get("/chat").Body.String()
	if strings.Contains(page, "And now?") || !strings.Contains(page, `href="/chat/`+itoa(c.ID)+`"`) || !strings.Contains(page, "New conversation") {
		t.Error("chat page after New chat")
	}
	if page := a.get("/chat/" + itoa(c.ID)).Body.String(); !strings.Contains(page, "And now?") || !strings.Contains(page, `value="`+itoa(c.ID)+`"`) {
		t.Error("old conversation does not open")
	}
	for _, path := range []string{"/chat/999", "/chat/abc"} {
		if rec := a.get(path); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

func TestChatValidationAndFailures(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	for name, v := range map[string]url.Values{
		"empty":       {"model": {"claude-opus-5-5"}, "message": {"  "}},
		"bad model":   {"model": {"claude-opus-4-8"}, "message": {"hi"}},
		"bad project": {"model": {"claude-opus-5-5"}, "project_id": {"999"}, "message": {"hi"}},
	} {
		if rec := a.post("/chat", v); rec.Code != http.StatusUnprocessableEntity || rec.Header().Get("HX-Trigger") == "" {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if rec := a.post("/chat", url.Values{"chat_id": {"999"}, "model": {"claude-opus-5-5"}, "message": {"hi"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("unknown chat: %d", rec.Code)
	}

	// A refusal is stored as a failed reply with the reason.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "partial", StopReason: "refusal", RefusalExplanation: "policy"}, nil
	}
	if rec := a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "message": {"hi"}}); rec.Code != http.StatusOK {
		t.Fatalf("send: %d", rec.Code)
	}
	m := e.waitReply(lastReply(t, e.store).ID)
	if m.Status != store.ChatFailed || !strings.Contains(m.Error, "policy") {
		t.Fatalf("refusal: %+v", m)
	}

	// So is running out of requests (issue #182), in its own chat.
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: "partial", Timing: llm.Timing{Requests: 60}}, fmt.Errorf("%w (60 requests)", llm.ErrToolTurns)
	}
	first, _ := e.store.LatestChat(context.Background())
	a.post("/chat", url.Values{"model": {"claude-opus-5-5"}, "message": {"big job"}})
	if m := e.waitReply(lastReply(t, e.store).ID); m.Status != store.ChatFailed || !strings.Contains(m.Error, "stopped after 60 model requests") {
		t.Fatalf("request limit: %+v", m)
	}

	// While a reply streams, another message is rejected.
	release := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		<-release
		return llm.Result{Text: "ok", StopReason: "end_turn"}, nil
	}
	c := first
	a.post("/chat", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-opus-5-5"}, "message": {"one"}})
	if rec := a.post("/chat", url.Values{"chat_id": {itoa(c.ID)}, "model": {"claude-opus-5-5"}, "message": {"two"}}); rec.Code != http.StatusConflict {
		t.Errorf("busy: %d", rec.Code)
	}
	close(release)
	if m := e.waitReply(lastReply(t, e.store).ID); m.Status != store.ChatDone {
		t.Fatalf("after release: %+v", m)
	}
	// The failed turn's user message is merged with the next one.
	calls := e.fake.Calls()
	last := calls[len(calls)-1].Messages
	if len(last) != 1 || last[0].Text != "hi\n\none" {
		t.Fatalf("history after failure: %+v", last)
	}
}

// basePrefix is the implicit base prompt up to its additional-requirements
// placeholder, which ends it (issue #40).
func basePrefix() string {
	return strings.TrimSuffix(prompt.WithBase("X"), "X")
}
