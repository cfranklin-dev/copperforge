package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/chat"
	"copperforge/internal/forge"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

const (
	chatMaxMessage = 100_000          // characters per user message
	chatMaxTokens  = 32_000           // output cap per reply
	chatTimeout    = 15 * time.Minute // per reply
)

// chatHistoryLen is how many conversations the chat page lists.
const chatHistoryLen = 50

// chatData drives the chat page (issue #25).
type chatData struct {
	ChatID    int64  // 0 = no chat yet; one is created on the first message
	Model     string // selected option: a chat model ID or "agent:<id>"
	ProjectID int64
	Models    []chat.Model
	Agents    []store.Agent // agents offered in chat (issue #37)
	Projects  []store.Project
	Messages  []store.ChatMessage
	History   []store.ChatSummary
	HasAPIKey bool
}

// loadChat prepares the chat page for conversation id, or for the most
// recent conversation when id is 0. A missing id is ErrNotFound.
func (s *Server) loadChat(ctx context.Context, id int64) (chatData, error) {
	d := chatData{Model: chat.DefaultModel, Models: chat.Models}
	key, _ := s.APIKey(ctx)
	d.HasAPIKey = key != ""
	var err error
	if d.Projects, err = s.store.ListProjects(ctx); err != nil {
		return d, err
	}
	if d.History, err = s.store.ListChats(ctx, chatHistoryLen); err != nil {
		return d, err
	}
	if d.Agents, err = s.store.ListChatAgents(ctx); err != nil {
		return d, err
	}
	var c store.Chat
	if id != 0 {
		c, err = s.store.GetChat(ctx, id)
	} else if c, err = s.store.LatestChat(ctx); errors.Is(err, store.ErrNotFound) {
		return d, nil
	}
	if err != nil {
		return d, err
	}
	d.ChatID, d.ProjectID = c.ID, c.ProjectID
	if _, ok := chat.FindModel(c.Model); ok {
		d.Model = c.Model
	}
	for _, a := range d.Agents {
		if a.ID == c.AgentID {
			d.Model = agentOption(a.ID)
		}
	}
	d.Messages, err = s.store.ListChatMessages(ctx, c.ID)
	return d, err
}

// handleChatPage shows the chat page with the latest conversation, or with
// the one named in the path.
func (s *Server) handleChatPage(w http.ResponseWriter, r *http.Request) {
	var id int64
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = pathID(r, "id"); !ok {
			s.notFound(w, r)
			return
		}
	}
	d, err := s.loadChat(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "chat", "chat", "Chat", d)
}

// agentOption is the model dropdown value for an agent.
func agentOption(id int64) string { return "agent:" + strconv.FormatInt(id, 10) }

// chatSelection reads and validates the model and project dropdowns. The
// model dropdown names a chat model, or an agent enabled for chat as
// "agent:<id>" (issue #37), which replies with its own model.
func (s *Server) chatSelection(ctx context.Context, f formData) (sp store.ChatSpeaker, projectID int64) {
	sp.Model = f.Get("model")
	if v, ok := strings.CutPrefix(sp.Model, "agent:"); ok {
		id, err := strconv.ParseInt(v, 10, 64)
		var a store.Agent
		if err == nil && id > 0 {
			a, err = s.store.GetAgent(ctx, id)
		}
		if err != nil || id <= 0 || !a.ChatEnabled {
			f.Errors["model"] = "That agent is not available in chat; choose another."
		} else {
			sp = store.ChatSpeaker{Model: a.Model, AgentID: a.ID, Agent: a.Name}
		}
	} else if _, ok := chat.FindModel(sp.Model); !ok {
		f.Errors["model"] = "Choose a model from the list."
	}
	if v := strings.TrimSpace(f.Get("project_id")); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err == nil && id > 0 {
			if _, err = s.store.GetProject(ctx, id); err == nil {
				projectID = id
			}
		}
		if projectID == 0 {
			f.Errors["project_id"] = "That project no longer exists."
		}
	}
	return sp, projectID
}

// chatProblem reports a validation error as a toast and leaves the page as is.
func (s *Server) chatProblem(w http.ResponseWriter, status int, msg string) {
	s.toast(w, msg)
	w.Header().Set("HX-Reswap", "none")
	w.WriteHeader(status)
}

func firstError(e formErrors) string {
	for _, k := range []string{"message", "model", "project_id", "chat_id"} {
		if m, ok := e[k]; ok {
			return m
		}
	}
	return "Invalid request."
}

// handleChatSend stores the user's message, starts generating the reply in
// the background and returns both messages; the reply streams over SSE.
func (s *Server) handleChatSend(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	text := f.text("message", "Message", true, chatMaxMessage)
	speaker, projectID := s.chatSelection(ctx, f)
	var chatID int64
	if v := f.Get("chat_id"); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil || id <= 0 {
			f.Errors["chat_id"] = "Unknown conversation; start a new chat."
		}
		chatID = id
	}
	if f.Errors.any() {
		s.chatProblem(w, http.StatusUnprocessableEntity, firstError(f.Errors))
		return
	}
	if chatID == 0 {
		id, err := s.store.CreateChatAs(ctx, projectID, speaker)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		chatID = id
	}
	userID, replyID, err := s.store.AddChatTurnAs(ctx, chatID, projectID, speaker, text)
	switch {
	case errors.Is(err, store.ErrChatBusy):
		s.chatProblem(w, http.StatusConflict, "Wait for the current reply to finish.")
		return
	case errors.Is(err, store.ErrNotFound):
		s.chatProblem(w, http.StatusUnprocessableEntity, "Unknown conversation; start a new chat.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	s.startReply(chatID, replyID)

	user, err := s.store.GetChatMessage(ctx, userID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	reply, err := s.store.GetChatMessage(ctx, replyID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// First turn: the user message is the chat's first, so the empty-state
	// hint is still on the page and must be removed.
	first := false
	if msgs, err := s.store.ListChatMessages(ctx, chatID); err == nil && len(msgs) > 0 {
		first = msgs[0].ID == userID
	}
	s.fragment(w, r, http.StatusOK, "chat", "chat-turn", map[string]any{
		"ChatID": chatID, "First": first, "Messages": []store.ChatMessage{user, reply},
	})
}

// handleChatNew starts a fresh conversation and re-renders the chat page.
func (s *Server) handleChatNew(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	f := newForm(r)
	speaker, projectID := s.chatSelection(ctx, f)
	if f.Errors.any() {
		speaker, projectID = store.ChatSpeaker{Model: chat.DefaultModel}, 0
	}
	// Reuse the latest chat if it is still empty, so repeated clicks do not
	// pile up empty conversations.
	reuse := int64(0)
	if c, err := s.store.LatestChat(ctx); err == nil {
		if msgs, err := s.store.ListChatMessages(ctx, c.ID); err == nil && len(msgs) == 0 {
			reuse = c.ID
		}
	}
	if reuse == 0 {
		if _, err := s.store.CreateChatAs(ctx, projectID, speaker); err != nil {
			s.serverError(w, r, err)
			return
		}
	} else if err := s.store.UpdateChatAs(ctx, reuse, projectID, speaker); err != nil {
		s.serverError(w, r, err)
		return
	}
	d, err := s.loadChat(ctx, 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, r, http.StatusOK, "chat", "chat-fragment", d)
}

// handleChatMessage renders one message (used to finalise a streamed reply).
func (s *Server) handleChatMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	m, err := s.store.GetChatMessage(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if _, live := s.chatLive.Snapshot(id); m.Streaming() && !live {
		// Stored as streaming but nothing is generating it (its final write
		// failed): show it as interrupted so the browser does not reconnect.
		m.Status, m.Error = store.ChatFailed, "interrupted"
	}
	data := map[string]any{"Message": m}
	if !m.Streaming() {
		// The reply may have created a project and attached the chat to it
		// (issue #22): refresh the selector so the next message keeps it.
		if c, err := s.store.GetChat(r.Context(), m.ChatID); err == nil {
			if projects, err := s.store.ListProjects(r.Context()); err == nil {
				data["Select"] = map[string]any{"Projects": projects, "ProjectID": c.ProjectID, "OOB": true}
			}
			// The list shows the new chat's title and order.
			if history, err := s.store.ListChats(r.Context(), chatHistoryLen); err == nil {
				data["History"] = map[string]any{"History": history, "ChatID": c.ID, "OOB": true}
			}
		}
	}
	s.fragment(w, r, http.StatusOK, "chat", "chat-message-fragment", data)
}

// handleChatEvents streams a reply as it is generated. It never starts
// generation, so EventSource reconnects are harmless.
func (s *Server) handleChatEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	if _, err := s.store.GetChatMessage(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	sw := &sseWriter{w: w, rc: http.NewResponseController(w)}

	snap, events, unsubscribe, live := s.chatLive.Subscribe(id)
	defer unsubscribe()
	if !live {
		// Finished (or interrupted) before we subscribed: the browser
		// fetches the stored message.
		_ = sw.event("done", "done")
		return
	}
	if sw.event("snap", html.EscapeString(snap)) != nil {
		return
	}
	ticker := time.NewTicker(sseSnapshotInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			text, ok := s.chatLive.Snapshot(id)
			if !ok {
				continue // done is about to arrive on events
			}
			if sw.event("snap", html.EscapeString(text)) != nil {
				return
			}
		case ev, open := <-events:
			if !open {
				_ = sw.event("done", "done")
				return
			}
			// Coalesce queued deltas into one message.
			var b strings.Builder
			b.WriteString(ev.Text)
		drain:
			for b.Len() < 64<<10 {
				select {
				case next, open := <-events:
					if !open {
						if sw.event("delta", html.EscapeString(b.String())) != nil {
							return
						}
						_ = sw.event("done", "done")
						return
					}
					b.WriteString(next.Text)
				default:
					break drain
				}
			}
			if sw.event("delta", html.EscapeString(b.String())) != nil {
				return
			}
		}
	}
}

// startReply generates an assistant reply in the background, detached from
// the request but stopped by server shutdown.
func (s *Server) startReply(chatID, replyID int64) {
	if !s.chatLive.Start(replyID) {
		return
	}
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		defer s.chatLive.Finish(replyID)
		ctx, cancel := context.WithTimeout(s.chatCtx, chatTimeout)
		defer cancel()
		m := s.generateReply(ctx, chatID, replyID)
		if err := s.store.FinishChatMessage(context.WithoutCancel(ctx), m); err != nil {
			s.log.Error("save chat reply", "message", replyID, "err", err)
		}
	}()
}

// generateReply runs the model over the conversation and returns the reply
// to store. Errors are recorded on the message, never returned.
func (s *Server) generateReply(ctx context.Context, chatID, replyID int64) store.ChatMessage {
	out := store.ChatMessage{ID: replyID, Status: store.ChatFailed}
	c, err := s.store.GetChat(ctx, chatID)
	if err != nil {
		out.Error = "conversation not found"
		return out
	}
	msgs, err := s.store.ListChatMessages(ctx, chatID)
	if err != nil {
		out.Error = "could not load the conversation"
		s.log.Error("load chat", "chat", chatID, "err", err)
		return out
	}
	req, err := s.chatRequest(ctx, c, chatHistory(msgs, replyID), false)
	if err != nil {
		out.Error = err.Error()
		return out
	}
	res, err := s.llm.Generate(ctx, req, func(d string) { s.chatLive.Append(replyID, d) })
	// Where the wait before the reply's first text goes (issue #156).
	ms := func(d time.Duration) int64 {
		if d == 0 {
			return -1
		}
		return d.Milliseconds()
	}
	s.log.Info("chat timing", "message", replyID, "first_event_ms", ms(res.Timing.FirstEvent),
		"first_block_ms", ms(res.Timing.FirstBlock), "first_text_ms", ms(res.Timing.FirstText), "requests", res.Timing.Requests)
	out.Content, out.InputTokens, out.OutputTokens = prompt.StripActions(res.Text), res.InputTokens, res.OutputTokens
	out.CacheReadTokens, out.CacheWriteTokens, out.Compaction = res.CacheReadTokens, res.CacheWriteTokens, res.Compaction
	switch {
	case err != nil && errors.Is(context.Cause(ctx), context.Canceled):
		out.Error = "interrupted: the server shut down"
	case errors.Is(err, llm.ErrToolTurns):
		out.Error = fmt.Sprintf("the reply was stopped after %d model requests without finishing; ask for a smaller part of the work at a time", res.Timing.Requests)
	case err != nil:
		out.Error = llm.Describe(err)
	case res.StopReason == "refusal":
		out.Error = "the model declined to respond"
		if res.RefusalExplanation != "" {
			out.Error += ": " + res.RefusalExplanation
		}
	case res.StopReason == "max_tokens":
		out.Error = fmt.Sprintf("the reply hit the %d-token limit and was cut off", req.MaxTokens)
	case res.StopReason == "model_context_window_exceeded":
		out.Error = "the conversation is too long for the model's context window; start a new chat"
	default:
		out.Status = store.ChatDone
	}
	return out
}

// chatRequest builds the request for the chat's next reply from history: the
// model or agent settings, system prompt and tools. With estimate set it is
// only used to count tokens (issue #45): the repository is not opened, and
// the repository tools are assumed available.
func (s *Server) chatRequest(ctx context.Context, c store.Chat, history []llm.Message, estimate bool) (llm.Request, error) {
	var agent *store.Agent
	if c.AgentID != 0 {
		a, err := s.store.GetAgent(ctx, c.AgentID)
		if err != nil || !a.ChatEnabled {
			return llm.Request{}, errors.New("this agent is no longer available in chat; choose another model or agent")
		}
		agent = &a
	}
	system, err := s.chatSystemPrompt(ctx, c, agent)
	if err != nil {
		return llm.Request{}, err
	}
	req := llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), c.Model),
		System:       system,
		SystemPrefix: chat.CachePrefix(agent), // issue #51
		Messages:     history,
		MaxTokens:    chatMaxTokens,
		Fallbacks:    s.fallbacksEnabled(ctx),
		// Chat history has no limit, so long conversations are compacted
		// server-side (issue #58).
		Compact: true,
	}
	if agent != nil {
		// An agent replies with its own settings (issue #37), read live so
		// edits to the agent apply to the next reply.
		req.Model = llm.Lookup(s.catalog(ctx), agent.Model)
		req.Effort, req.MaxTokens = agent.Effort, agent.MaxTokens
	}
	s.chatTools(ctx, c, &req, estimate)
	return req, nil
}

// chatSystemPrompt builds the system prompt for the chat's model, or agent
// when not nil, and project.
func (s *Server) chatSystemPrompt(ctx context.Context, c store.Chat, agent *store.Agent) (string, error) {
	var project *store.Project
	var workflows []chat.Workflow
	if c.ProjectID != 0 {
		p, err := s.store.GetProject(ctx, c.ProjectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("could not load the project")
		}
		if err == nil {
			project = &p
			wfs, err := s.store.ListWorkflows(ctx, p.ID)
			if err != nil {
				return "", fmt.Errorf("could not load the project's workflows")
			}
			for _, wf := range wfs {
				cw := chat.Workflow{Name: wf.Name, Description: wf.Description}
				steps, err := s.store.ListSteps(ctx, wf.ID)
				if err != nil {
					return "", fmt.Errorf("could not load the project's workflows")
				}
				for _, st := range steps {
					if st.NoModel() {
						cw.Steps = append(cw.Steps, st.Name+" ("+st.Kind+" step)")
					} else {
						cw.Steps = append(cw.Steps, fmt.Sprintf("%s (agent %s)", st.Name, st.AgentName))
					}
				}
				workflows = append(workflows, cw)
			}
		}
	}
	var system string
	if agent != nil {
		system = chat.AgentSystemPrompt(*agent, project, workflows)
	} else {
		var err error
		if system, err = chat.SystemPrompt(c.Model, time.Now(), project, workflows); err != nil {
			return "", err
		}
	}
	if project != nil {
		// How the project deploys to nodes (issue #126); its context is
		// already in the chat's own project section. Chats can write files,
		// so they get the tech preferences (issue #184) and the footer
		// instruction (issue #189) too.
		system = prompt.WithProjectContext(system, prompt.Project{Name: project.Name, Deployment: s.store.DeploymentNote(ctx, project.ID),
			TechPrefs: s.store.TechPrefsNote(ctx, project.ID), MadeIn: !project.NoMadeIn}, "")
	}
	return system, nil
}

// chatHistory turns stored messages into API turns: it stops before the reply
// being generated, skips failed or unfinished replies, and merges the
// consecutive user messages that leaves behind. When a reply started with a
// compaction block (issue #58), the turns before it are dropped: the API
// replaces them with the block's summary anyway, so only the user turn that
// led to it is kept to open the conversation.
func chatHistory(msgs []store.ChatMessage, replyID int64) []llm.Message {
	var out []llm.Message
	for _, m := range msgs {
		if m.ID == replyID {
			break
		}
		if m.Role == store.ChatRoleAssistant && (m.Status != store.ChatDone || strings.TrimSpace(m.Content) == "") {
			continue
		}
		role := "user"
		if m.Role == store.ChatRoleAssistant {
			role = "assistant"
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Text += "\n\n" + m.Content
			if m.Compaction != "" {
				out[n-1].Compaction = m.Compaction
			}
			continue
		}
		out = append(out, llm.Message{Role: role, Text: m.Content, Compaction: m.Compaction})
	}
	for i := len(out) - 1; i > 0; i-- {
		if out[i].Compaction != "" {
			return out[i-1:]
		}
	}
	return out
}

// chatTools gives a reply its tools: the setup tools that create projects
// and workflows (issue #22) always, and the repository tools (issue #23)
// and issue/pull request tools (issue #24) when the chat is about a project. Repository reads see the chat's branch
// (or the project's base branch); writes are committed to the chat's own
// branch, never pushed. When the repository cannot be opened the reply goes
// ahead without repository tools and says why.
func (s *Server) chatTools(ctx context.Context, c store.Chat, req *llm.Request, estimate bool) {
	setup := chatSetup{s: s, chatID: c.ID}
	req.Tools = setupTools()
	req.System += setupToolsPrompt
	var ws *gitrepo.ChatWorkspace
	if c.ProjectID != 0 {
		var err error
		if !estimate {
			ws, err = s.repos.ForChat(ctx, c.ProjectID, c.ID)
		}
		if err != nil {
			ws = nil
			if ctx.Err() == nil {
				s.log.Warn("chat repository tools unavailable", "chat", c.ID, "err", err)
				req.System += "\n\n<repository_tools>The project's repository could not be opened, so you have no repository tools in this reply (" +
					err.Error() + "). Tell the person if they ask you to read or change files.</repository_tools>"
			}
		} else {
			where := fmt.Sprintf("Each change is committed at once to this chat's own branch %s in Copperforge's copy of the repository "+
				"(never to the default branch, and never pushed automatically); mention the files you changed in your reply.", gitrepo.ChatBranch(c.ID))
			req.System += repotools.Instructions(true, where)
			req.Tools = append(req.Tools, repotools.Tools(true)...)
		}
	}
	// Issue and pull request tools (issue #24) do not need Copperforge's copy
	// of the repository, so they are offered even when it cannot be opened.
	var fc *forge.Client
	if c.ProjectID != 0 {
		var err error
		if fc, err = s.repos.Forge(ctx, c.ProjectID); err != nil {
			fc = nil
			s.log.Warn("chat forge tools unavailable", "chat", c.ID, "err", err)
		} else if fc != nil {
			req.System += forge.Instructions(fc)
			req.Tools = append(req.Tools, forge.Tools()...)
		}
	}
	req.RunTool = func(ctx context.Context, call llm.ToolCall) llm.ToolResult {
		if isSetupTool(call.Name) {
			return setup.run(ctx, call)
		}
		if fc != nil && forge.IsTool(call.Name) {
			return forge.Run(ctx, fc, call)
		}
		if ws == nil {
			return llm.ToolResult{Content: "error: no repository tools in this conversation", IsError: true}
		}
		return repotools.Run(ctx, ws, true, call)
	}
}
