package web

// Token estimates (issue #45): the chat composer and the workflow run form
// ask the Anthropic token-counting endpoint how many input tokens the next
// request would use. Counting is free, generates nothing and is never done
// while a page renders: htmx asks for the estimate after the page loads.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/engine"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// estimateTimeout bounds one estimate request, including every count call.
const estimateTimeout = 15 * time.Second

// chatEstimate is the chat composer's estimate fragment.
type chatEstimate struct {
	Tokens  int64
	Problem string // why there is no estimate, if there is none
}

// handleChatEstimate counts the input tokens of the reply the composer would
// request: system prompt, conversation so far, the draft and tool
// definitions, for the selected model or agent and project.
func (s *Server) handleChatEstimate(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), estimateTimeout)
	defer cancel()
	f := newForm(r)
	draft := strings.TrimSpace(f.Get("message"))
	speaker, projectID := s.chatSelection(ctx, f)
	render := func(e chatEstimate) { s.fragment(w, r, http.StatusOK, "chat", "chat-estimate", e) }
	if f.Errors.any() {
		render(chatEstimate{Problem: firstError(f.Errors)})
		return
	}
	if key, _ := s.APIKey(ctx); key == "" {
		render(chatEstimate{Problem: "no API key"})
		return
	}
	c := store.Chat{ProjectID: projectID, Model: speaker.Model, AgentID: speaker.AgentID}
	var history []llm.Message
	if id, err := strconv.ParseInt(f.Get("chat_id"), 10, 64); err == nil && id > 0 {
		if msgs, err := s.store.ListChatMessages(ctx, id); err == nil {
			c.ID = id
			history = chatHistory(msgs, 0)
		}
	}
	if draft != "" {
		if n := len(history); n > 0 && history[n-1].Role == "user" {
			history[n-1].Text += "\n\n" + draft
		} else {
			history = append(history, llm.Message{Role: "user", Text: draft})
		}
	}
	// Count up to the next user turn: with no draft, a placeholder stands in
	// for it, because a conversation may not end on an assistant turn.
	if n := len(history); n == 0 || history[n-1].Role != "user" {
		history = append(history, llm.Message{Role: "user", Text: "."})
	}
	req, err := s.chatRequest(ctx, c, history, true)
	if err != nil {
		render(chatEstimate{Problem: err.Error()})
		return
	}
	n, err := s.llm.CountTokens(ctx, req)
	if err != nil {
		s.log.Warn("chat token estimate", "err", err)
		render(chatEstimate{Problem: llm.Describe(err)})
		return
	}
	render(chatEstimate{Tokens: n})
}

// stepEstimate is one row of a workflow estimate.
type stepEstimate struct {
	Name      string
	Kind      string // step kind; steps that call no model are not counted
	Agent     string
	Model     string
	Tokens    int64
	MaxOutput int64
	Tools     bool   // the step has repository tools, so tool results add to its input
	Condition bool   // the step may be skipped
	Earlier   bool   // the prompt references earlier outputs, counted as empty
	Problem   string // why the step has no estimate
}

// workflowEstimate is the workflow run form's estimate fragment.
type workflowEstimate struct {
	Steps     []stepEstimate
	Total     int64
	MaxOutput int64
	Problem   string
}

// handleWorkflowEstimate counts each agent step's input tokens for the run the
// form would start: its system prompt (with project context and tool
// definitions) and its prompt rendered with the form's input and variables.
// Earlier steps' outputs are not known yet and count as empty.
func (s *Server) handleWorkflowEstimate(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), estimateTimeout)
	defer cancel()
	est := s.workflowEstimate(ctx, wf, strings.TrimSpace(r.PostFormValue("input")), runVariables(r.PostForm))
	s.fragment(w, r, http.StatusOK, "workflow", "workflow-estimate", est)
}

func (s *Server) workflowEstimate(ctx context.Context, wf store.Workflow, input string, vars map[string]string) workflowEstimate {
	var est workflowEstimate
	if key, _ := s.APIKey(ctx); key == "" {
		est.Problem = "Add an Anthropic API key on the Settings page to estimate tokens."
		return est
	}
	steps, err := s.store.ListSteps(ctx, wf.ID)
	if err != nil {
		est.Problem = "Could not load the steps."
		return est
	}
	defs, err := s.store.ListVariables(ctx, wf.ID)
	if err != nil {
		est.Problem = "Could not load the variables."
		return est
	}
	resolved, err := store.ResolveVariables(defs, vars)
	if errors.Is(err, store.ErrInvalidVariable) {
		est.Problem = strings.TrimPrefix(err.Error(), store.ErrInvalidVariable.Error()+": ") + "."
		return est
	} else if err != nil {
		est.Problem = "Could not read the variables."
		return est
	}
	project, err := s.store.GetProject(ctx, wf.ProjectID)
	if err != nil {
		est.Problem = "Could not load the project."
		return est
	}
	data := prompt.Data{
		Input: input,
		Project: prompt.Project{Name: project.Name, RepoURL: project.RepoURL, DefaultBranch: project.DefaultBranch,
			Description: project.Description, Context: project.Context, Deployment: s.store.DeploymentNote(ctx, project.ID),
			TechPrefs: s.store.TechPrefsNote(ctx, project.ID), // issue #184
			MadeIn:    !project.NoMadeIn},                     // issue #189
		Steps: map[string]string{},
		Vars:  resolved,
	}
	data.Workflow.Name = wf.Name
	data.Run.Trigger = "manual"
	fc, _ := s.repos.Forge(ctx, wf.ProjectID)
	dn := s.devNodeSession(ctx, wf.ProjectID) // the dev node tools' definitions count too (issue #128)
	catalog := s.catalog(ctx)
	fallbacks := s.fallbacksEnabled(ctx)
	for _, st := range steps {
		row := stepEstimate{Name: st.Name, Kind: st.Kind, Condition: strings.TrimSpace(st.Condition) != ""}
		if st.NoModel() {
			est.Steps = append(est.Steps, row)
			data.Steps[st.Name] = ""
			continue
		}
		row.Earlier = strings.Contains(st.PromptTemplate, ".Previous") || strings.Contains(st.PromptTemplate, "step ")
		var a store.Agent
		if p, ok := profile.Lookup(st.Builtin); ok { // a built-in profile (issue #122)
			a = store.Agent{Name: p.Name, Model: p.Model, Effort: p.Effort, MaxTokens: p.MaxTokens, SystemPrompt: p.SystemPrompt, BaseModules: p.BaseModules}
		} else if a, err = s.store.GetAgent(ctx, st.AgentID); err != nil {
			row.Problem = "agent not found"
			est.Steps = append(est.Steps, row)
			data.Steps[st.Name] = ""
			continue
		}
		row.Agent, row.Model, row.MaxOutput, row.Tools = a.Name, a.Model, a.MaxTokens, st.RepoAccess != ""
		rs := store.RunStep{Name: st.Name, AgentName: a.Name, Model: a.Model, Effort: a.Effort, MaxTokens: a.MaxTokens, SystemPrompt: a.SystemPrompt,
			SkipBasePrompt: a.SkipBasePrompt, BaseModules: a.BaseModules, PromptTemplate: st.PromptTemplate, RepoAccess: st.RepoAccess,
			Kind: st.Kind, Batch: st.Batch, NodeTools: st.NodeTools}
		rendered, err := prompt.Render(st.PromptTemplate, data)
		data.Steps[st.Name] = ""
		if err != nil {
			row.Problem = "prompt template: " + err.Error()
			est.Steps = append(est.Steps, row)
			continue
		}
		var tp engine.ToolSession // template proposals (issue #143) and downloads (issue #154)
		if rs.RepoAccess != "" {
			tp = stepTools{s}.Open(ctx, store.Run{ProjectID: wf.ProjectID}, rs)
		}
		req := engine.StepRequest(rs, llm.Lookup(catalog, a.Model), rendered, data.Project, fc, dn, tp, fallbacks, 0)
		n, err := s.llm.CountTokens(ctx, req)
		if err != nil {
			s.log.Warn("workflow token estimate", "workflow", wf.ID, "step", st.Name, "err", err)
			row.Problem = llm.Describe(err)
			est.Steps = append(est.Steps, row)
			continue
		}
		row.Tokens = n
		est.Total += n
		est.MaxOutput += a.MaxTokens
		est.Steps = append(est.Steps, row)
	}
	return est
}
