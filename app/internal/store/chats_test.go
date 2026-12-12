package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestChats(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.LatestChat(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("latest on empty db: %v", err)
	}
	pid, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.CreateChat(ctx, 0, "claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddChatTurn(ctx, 999, 0, "claude-opus-5-5", "hi"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("turn on missing chat: %v", err)
	}
	uid, rid, err := s.AddChatTurn(ctx, id, pid, "claude-haiku-5-5", "hello")
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.GetChat(ctx, id)
	if err != nil || c.ProjectID != pid || c.Model != "claude-haiku-5-5" {
		t.Fatalf("chat after turn: %+v %v", c, err)
	}
	if _, _, err := s.AddChatTurn(ctx, id, pid, "claude-haiku-5-5", "again"); !errors.Is(err, ErrChatBusy) {
		t.Fatalf("second turn while streaming: %v", err)
	}
	reply, err := s.GetChatMessage(ctx, rid)
	if err != nil || !reply.Streaming() || reply.Role != ChatRoleAssistant || reply.Model != "claude-haiku-5-5" {
		t.Fatalf("reply: %+v %v", reply, err)
	}
	reply.Content, reply.Status, reply.InputTokens, reply.OutputTokens = "Hi!", ChatDone, 10, 2
	if err := s.FinishChatMessage(ctx, reply); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.ListChatMessages(ctx, id)
	if err != nil || len(msgs) != 2 || msgs[0].ID != uid || msgs[0].Content != "hello" || msgs[1].Content != "Hi!" || msgs[1].OutputTokens != 2 {
		t.Fatalf("messages: %+v %v", msgs, err)
	}

	// A restart leaves streaming replies behind; they are marked failed.
	_, rid2, err := s.AddChatTurn(ctx, id, pid, "claude-opus-5-5", "more")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.FailStreamingChatMessages(ctx, "interrupted"); err != nil || n != 1 {
		t.Fatalf("fail streaming: %d %v", n, err)
	}
	if m, _ := s.GetChatMessage(ctx, rid2); m.Status != ChatFailed || m.Error != "interrupted" {
		t.Fatalf("after reset: %+v", m)
	}

	// Deleting the project keeps the chat, without a project.
	if err := s.DeleteProject(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if c, err := s.GetChat(ctx, id); err != nil || c.ProjectID != 0 {
		t.Fatalf("chat after project delete: %+v %v", c, err)
	}

	id2, _ := s.CreateChat(ctx, 0, "claude-opus-5-5")
	if err := s.UpdateChat(ctx, id2, 0, "claude-fable-5-2"); err != nil {
		t.Fatal(err)
	}
	if c, err := s.LatestChat(ctx); err != nil || c.ID != id2 || c.Model != "claude-fable-5-2" {
		t.Fatalf("latest: %+v %v", c, err)
	}
}

func TestListChats(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if list, err := s.ListChats(ctx, 10); err != nil || len(list) != 0 {
		t.Fatalf("empty db: %+v %v", list, err)
	}
	pid, err := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	empty, _ := s.CreateChat(ctx, 0, "claude-opus-5-5") // older empty chat: hidden
	a, _ := s.CreateChat(ctx, pid, "claude-opus-5-5")
	long := "Plan   the\ncheckout " + strings.Repeat("é", 100)
	if _, _, err := s.AddChatTurn(ctx, a, pid, "claude-opus-5-5", long); err != nil {
		t.Fatal(err)
	}
	latest, _ := s.CreateChat(ctx, 0, "claude-haiku-5-5") // latest empty chat: shown

	list, err := s.ListChats(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != latest || list[1].ID != a {
		t.Fatalf("list: %+v (empty chat %d)", list, empty)
	}
	if list[0].Title != "" || list[0].Messages != 0 || list[0].ProjectName != "" {
		t.Errorf("latest: %+v", list[0])
	}
	got := list[1]
	if got.ProjectName != "Shop" || got.ProjectID != pid || got.Messages != 2 {
		t.Errorf("chat: %+v", got)
	}
	if !strings.HasPrefix(got.Title, "Plan the checkout é") || !strings.HasSuffix(got.Title, "…") || utf8.RuneCountInString(got.Title) != chatTitleLen+1 {
		t.Errorf("title %q", got.Title)
	}
	if list, _ := s.ListChats(ctx, 1); len(list) != 1 {
		t.Errorf("limit: %d", len(list))
	}
}

// TestChatAgents covers issue #37: the chat toggle on agents, chats
// replying as an agent, and agent deletion leaving the chat on its model.
func TestChatAgents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	on, _ := s.CreateAgent(ctx, Agent{Name: "Zed", Model: "claude-sonnet-5-5", Effort: "high", MaxTokens: 4000, ChatEnabled: true})
	off, _ := s.CreateAgent(ctx, Agent{Name: "Amy", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	list, err := s.ListChatAgents(ctx)
	if err != nil || len(list) != 1 || list[0].ID != on || !list[0].ChatEnabled {
		t.Fatalf("chat agents: %+v %v", list, err)
	}
	a, _ := s.GetAgent(ctx, off)
	a.ChatEnabled = true
	if err := s.UpdateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ListChatAgents(ctx); len(list) != 2 || list[0].Name != "Amy" {
		t.Fatalf("after enabling: %+v", list)
	}

	sp := ChatSpeaker{Model: "claude-sonnet-5-5", AgentID: on, Agent: "Zed"}
	chatID, err := s.CreateChatAs(ctx, 0, sp)
	if err != nil {
		t.Fatal(err)
	}
	_, replyID, err := s.AddChatTurnAs(ctx, chatID, 0, sp, "hello")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetChat(ctx, chatID); c.AgentID != on || c.Model != "claude-sonnet-5-5" {
		t.Fatalf("chat = %+v", c)
	}
	if m, _ := s.GetChatMessage(ctx, replyID); m.Agent != "Zed" || m.Model != "claude-sonnet-5-5" {
		t.Fatalf("reply = %+v", m)
	}
	if cs, _ := s.ListChats(ctx, 10); len(cs) != 1 || cs[0].AgentID != on {
		t.Fatalf("list = %+v", cs)
	}
	if err := s.DeleteAgent(ctx, on); err != nil {
		t.Fatal(err)
	}
	if c, err := s.GetChat(ctx, chatID); err != nil || c.AgentID != 0 || c.Model != "claude-sonnet-5-5" {
		t.Fatalf("chat after agent deletion: %+v %v", c, err)
	}
}
