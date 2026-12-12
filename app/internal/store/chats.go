package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Chat message roles and statuses.
const (
	ChatRoleUser      = "user"
	ChatRoleAssistant = "assistant"

	ChatDone      = "done"
	ChatStreaming = "streaming"
	ChatFailed    = "failed"
)

// ErrChatBusy is returned when a message is sent while a reply is still streaming.
var ErrChatBusy = errors.New("a reply is still being written")

// Chat is a conversation on the chat page.
type Chat struct {
	ID        int64
	ProjectID int64 // 0 = no project (planning a new one)
	Model     string
	AgentID   int64 // agent replying (issue #37); 0 = the claude.ai model
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Every chat-page query is limited to chats of kind 'chat'. The other kind,
// 'plan', is the conversations of the removed project Plan tab (issues #64,
// #119): kept for the Cost tab's totals, but never shown or continued.

// ChatMessage is one turn of a chat.
type ChatMessage struct {
	ID          int64
	ChatID      int64
	Role        string
	Content     string
	Model       string
	Agent       string // agent that wrote an assistant message; "" = a claude.ai model
	Status      string
	Error       string
	InputTokens int64 // uncached input (all input before issue #49)
	// Prompt-cache usage (issue #49).
	CacheReadTokens  int64
	CacheWriteTokens int64
	// Compaction is the raw JSON of the server-side compaction block the
	// reply started with (issue #58); later replies send it back in place of
	// the history it summarises.
	Compaction   string
	OutputTokens int64
	CreatedAt    time.Time
}

// TotalInput is all input tokens: uncached, cache reads and cache writes.
func (m ChatMessage) TotalInput() int64 {
	return m.InputTokens + m.CacheReadTokens + m.CacheWriteTokens
}

// Streaming reports whether the message is still being generated.
func (m ChatMessage) Streaming() bool { return m.Status == ChatStreaming }

const chatCols = `id, project_id, model, created_at, updated_at, agent_id`

func scanChat(sc interface{ Scan(...any) error }) (Chat, error) {
	var c Chat
	var pid, aid sql.NullInt64
	err := sc.Scan(&c.ID, &pid, &c.Model, &c.CreatedAt, &c.UpdatedAt, &aid)
	c.ProjectID, c.AgentID = pid.Int64, aid.Int64
	return c, err
}

const chatMessageCols = `id, chat_id, role, content, model, agent, status, error, input_tokens, output_tokens,
	cache_read_tokens, cache_write_tokens, compaction, created_at`

func scanChatMessage(sc interface{ Scan(...any) error }) (ChatMessage, error) {
	var m ChatMessage
	err := sc.Scan(&m.ID, &m.ChatID, &m.Role, &m.Content, &m.Model, &m.Agent, &m.Status, &m.Error, &m.InputTokens, &m.OutputTokens,
		&m.CacheReadTokens, &m.CacheWriteTokens, &m.Compaction, &m.CreatedAt)
	return m, err
}

func nullID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// ChatSpeaker is who replies in a chat: a claude.ai model, or an agent
// (issue #37) with its model.
type ChatSpeaker struct {
	Model   string
	AgentID int64  // 0 = the claude.ai model
	Agent   string // agent name, stored on its replies
}

// CreateChat starts a conversation. projectID 0 means no project.
func (s *Store) CreateChat(ctx context.Context, projectID int64, model string) (int64, error) {
	return s.CreateChatAs(ctx, projectID, ChatSpeaker{Model: model})
}

// CreateChatAs starts a conversation with the given speaker.
func (s *Store) CreateChatAs(ctx context.Context, projectID int64, sp ChatSpeaker) (int64, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO chats (project_id, model, agent_id, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
		nullID(projectID), sp.Model, nullID(sp.AgentID), now, now)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// GetChat returns one chat-page conversation.
func (s *Store) GetChat(ctx context.Context, id int64) (Chat, error) {
	c, err := scanChat(s.db.R.QueryRowContext(ctx, `SELECT `+chatCols+` FROM chats WHERE id = ? AND kind = 'chat'`, id))
	return c, mapErr(err)
}

// LatestChat returns the most recently active chat-page conversation, or
// ErrNotFound.
func (s *Store) LatestChat(ctx context.Context) (Chat, error) {
	c, err := scanChat(s.db.R.QueryRowContext(ctx, `SELECT `+chatCols+` FROM chats WHERE kind = 'chat' ORDER BY updated_at DESC, id DESC LIMIT 1`))
	return c, mapErr(err)
}

// ListChatMessages returns a chat's messages, oldest first.
func (s *Store) ListChatMessages(ctx context.Context, chatID int64) ([]ChatMessage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+chatMessageCols+` FROM chat_messages WHERE chat_id = ? ORDER BY id`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatMessage
	for rows.Next() {
		m, err := scanChatMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetChatMessage returns one message.
func (s *Store) GetChatMessage(ctx context.Context, id int64) (ChatMessage, error) {
	m, err := scanChatMessage(s.db.R.QueryRowContext(ctx, `SELECT `+chatMessageCols+` FROM chat_messages WHERE id = ?`, id))
	return m, mapErr(err)
}

// AddChatTurn records a user message and an empty streaming assistant reply,
// and updates the chat's model and project to the ones used for this turn.
// It returns ErrChatBusy if a reply in the chat is still streaming.
func (s *Store) AddChatTurn(ctx context.Context, chatID, projectID int64, model, text string) (userID, replyID int64, err error) {
	return s.AddChatTurnAs(ctx, chatID, projectID, ChatSpeaker{Model: model}, text)
}

// AddChatTurnAs is AddChatTurn with the speaker (model or agent) for the reply.
func (s *Store) AddChatTurnAs(ctx context.Context, chatID, projectID int64, sp ChatSpeaker, text string) (userID, replyID int64, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE chats SET project_id = ?, model = ?, agent_id = ?, updated_at = ? WHERE id = ? AND kind = 'chat'`,
			nullID(projectID), sp.Model, nullID(sp.AgentID), now, chatID)
		if err != nil {
			return mapErr(err)
		}
		if err := affected(res); err != nil {
			return err
		}
		var busy int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chat_messages WHERE chat_id = ? AND status = ?`, chatID, ChatStreaming).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return ErrChatBusy
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO chat_messages (chat_id, role, content, status, created_at) VALUES (?, ?, ?, ?, ?)`,
			chatID, ChatRoleUser, text, ChatDone, now)
		if err != nil {
			return err
		}
		if userID, err = res.LastInsertId(); err != nil {
			return err
		}
		res, err = tx.ExecContext(ctx, `INSERT INTO chat_messages (chat_id, role, model, agent, status, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			chatID, ChatRoleAssistant, sp.Model, sp.Agent, ChatStreaming, now)
		if err != nil {
			return err
		}
		replyID, err = res.LastInsertId()
		return err
	})
	return userID, replyID, err
}

// FinishChatMessage stores a reply's final text and outcome.
func (s *Store) FinishChatMessage(ctx context.Context, m ChatMessage) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE chat_messages SET content = ?, status = ?, error = ?, input_tokens = ?, output_tokens = ?,
		cache_read_tokens = ?, cache_write_tokens = ?, compaction = ? WHERE id = ?`, m.Content, m.Status, m.Error, m.InputTokens, m.OutputTokens,
		m.CacheReadTokens, m.CacheWriteTokens, m.Compaction, m.ID)
	if err != nil {
		return err
	}
	return affected(res)
}

// FailStreamingChatMessages marks replies left streaming (by a restart) as failed.
func (s *Store) FailStreamingChatMessages(ctx context.Context, reason string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE chat_messages SET status = ?, error = ? WHERE status = ?`, ChatFailed, reason, ChatStreaming)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// UpdateChat changes a chat's model and project and marks it active.
func (s *Store) UpdateChat(ctx context.Context, id, projectID int64, model string) error {
	return s.UpdateChatAs(ctx, id, projectID, ChatSpeaker{Model: model})
}

// UpdateChatAs changes a chat's speaker and project and marks it active.
func (s *Store) UpdateChatAs(ctx context.Context, id, projectID int64, sp ChatSpeaker) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE chats SET project_id = ?, model = ?, agent_id = ?, updated_at = ? WHERE id = ? AND kind = 'chat'`,
		nullID(projectID), sp.Model, nullID(sp.AgentID), s.now(), id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// ChatSummary is one entry of the chat history list.
type ChatSummary struct {
	Chat
	Title       string // start of the first user message; "" for an empty chat
	ProjectName string // "" when the chat has no project
	Messages    int
}

// chatTitleLen caps ChatSummary.Title, in characters.
const chatTitleLen = 80

// ListChats returns the most recently active chats, newest first. Empty
// chats are left out, except the latest one (the one "New chat" opened).
func (s *Store) ListChats(ctx context.Context, limit int) ([]ChatSummary, error) {
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT c.id, c.project_id, c.model, c.created_at, c.updated_at, c.agent_id,
		       COALESCE((SELECT substr(m.content, 1, ?) FROM chat_messages m -- room for collapsed whitespace
		                 WHERE m.chat_id = c.id AND m.role = 'user' ORDER BY m.id LIMIT 1), ''),
		       COALESCE(p.name, ''),
		       (SELECT COUNT(*) FROM chat_messages m WHERE m.chat_id = c.id)
		FROM chats c LEFT JOIN projects p ON p.id = c.project_id
		WHERE c.kind = 'chat' AND (EXISTS (SELECT 1 FROM chat_messages m WHERE m.chat_id = c.id)
		   OR c.id = (SELECT id FROM chats WHERE kind = 'chat' ORDER BY updated_at DESC, id DESC LIMIT 1))
		ORDER BY c.updated_at DESC, c.id DESC LIMIT ?`, 4*chatTitleLen, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChatSummary
	for rows.Next() {
		var cs ChatSummary
		var pid, aid sql.NullInt64
		if err := rows.Scan(&cs.ID, &pid, &cs.Model, &cs.CreatedAt, &cs.UpdatedAt, &aid, &cs.Title, &cs.ProjectName, &cs.Messages); err != nil {
			return nil, err
		}
		cs.ProjectID, cs.AgentID = pid.Int64, aid.Int64
		cs.Title = chatTitle(cs.Title)
		out = append(out, cs)
	}
	return out, rows.Err()
}

// chatTitle turns the start of a message into a one-line title.
func chatTitle(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > chatTitleLen {
		s = strings.TrimSpace(string(r[:chatTitleLen])) + "…"
	}
	return s
}
