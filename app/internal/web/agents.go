package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

type agentFormExtra struct {
	ID      int64
	Models  []llm.Model
	Efforts []string
	Modules []prompt.Module // base prompt modules to choose from (issue #53)
	Builtin bool            // a built-in agent (issue #122): name, role and prompt are fixed
}

// setModules marks the agent's base prompt modules as checked in a form.
func setModules(v url.Values, modules string) {
	for _, m := range prompt.ParseModules(modules) {
		v.Set("module_"+m, "on")
	}
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "agents", "agents", "Agents", agents)
}

func (s *Server) agentForm(r *http.Request, v url.Values, id int64) formData {
	return formData{Values: v, Errors: formErrors{}, Extra: agentFormExtra{ID: id, Models: s.catalog(r.Context()), Efforts: llm.Efforts, Modules: prompt.Modules}}
}

func (s *Server) handleAgentNew(w http.ResponseWriter, r *http.Request) {
	v := url.Values{"model": {s.defaultModel(r.Context())}, "effort": {"medium"}, "max_tokens": {"64000"}}
	setModules(v, prompt.AllModules)
	s.page(w, r, http.StatusOK, "agent_form", "agents", "New agent", s.agentForm(r, v, 0))
}

func (s *Server) handleAgentEdit(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	a, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	v := url.Values{
		"name": {a.Name}, "role": {a.Role}, "model": {a.Model}, "effort": {a.Effort},
		"max_tokens": {strconv.FormatInt(a.MaxTokens, 10)}, "system_prompt": {a.SystemPrompt},
	}
	if a.ChatEnabled {
		v.Set("chat_enabled", "on")
	}
	if a.SkipBasePrompt {
		v.Set("skip_base_prompt", "on")
	}
	setModules(v, a.BaseModules)
	f := s.agentForm(r, v, id)
	f.Extra = withBuiltin(f.Extra, a.IsBuiltin())
	s.page(w, r, http.StatusOK, "agent_form", "agents", "Edit "+a.Name, f)
}

// withBuiltin marks an agent form as a built-in agent's (issue #122): only
// the model, effort, max tokens and chat switch are editable.
func withBuiltin(x any, builtin bool) any {
	e := x.(agentFormExtra)
	e.Builtin = builtin
	return e
}

func (s *Server) handleAgentSave(w http.ResponseWriter, r *http.Request) {
	var id int64
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = pathID(r, "id"); !ok {
			s.notFound(w, r)
			return
		}
	}
	f := newForm(r)
	f.Extra = agentFormExtra{ID: id, Models: s.catalog(r.Context()), Efforts: llm.Efforts, Modules: prompt.Modules}
	if id > 0 {
		cur, err := s.store.GetAgent(r.Context(), id)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		if cur.IsBuiltin() {
			// Issue #122: a built-in agent's name, role and prompt come from
			// code; the store ignores them too.
			f.Values.Set("name", cur.Name)
			f.Values.Set("role", cur.Role)
			f.Values.Set("system_prompt", cur.SystemPrompt)
			f.Values.Del("skip_base_prompt")
			f.Values.Set("modules_form", "1")
			for _, m := range prompt.Modules {
				f.Values.Del("module_" + m.Key)
			}
			setModules(f.Values, cur.BaseModules)
			f.Extra = withBuiltin(f.Extra, true)
		}
	}
	a := s.agentFromForm(r.Context(), f, id)
	title := "New agent"
	if id > 0 {
		title = "Edit agent"
	}
	if f.Errors.any() {
		s.page(w, r, http.StatusUnprocessableEntity, "agent_form", "agents", title, f)
		return
	}
	var err error
	if id > 0 {
		err = s.store.UpdateAgent(r.Context(), a)
	} else {
		id, err = s.store.CreateAgent(r.Context(), a)
	}
	if errors.Is(err, store.ErrConflict) {
		f.Errors["name"] = "An agent with this name already exists."
		s.page(w, r, http.StatusUnprocessableEntity, "agent_form", "agents", title, f)
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "agent.saved", "Agent \""+a.Name+"\" saved ("+a.Model+", effort "+a.Effort+")")
	s.setFlash(w, r, "ok", "Agent saved.")
	s.redirect(w, r, "/agents")
}

// agentFromForm reads and validates an agent form (also used for agents in
// imported workflow files, issue #95).
func (s *Server) agentFromForm(ctx context.Context, f formData, id int64) store.Agent {
	a := store.Agent{
		ID:           id,
		Name:         f.text("name", "Name", true, 100),
		Role:         f.text("role", "Role", false, 300),
		Model:        f.text("model", "Model", true, 100),
		Effort:       f.text("effort", "Effort", true, 10),
		MaxTokens:    f.number("max_tokens", "Max output tokens", 2048, 128000),
		SystemPrompt: f.text("system_prompt", "System prompt", false, 100000),
		ChatEnabled:  f.checked("chat_enabled"),

		SkipBasePrompt: f.checked("skip_base_prompt"),
	}
	var modules []string
	for _, m := range prompt.Modules {
		if f.checked("module_" + m.Key) {
			modules = append(modules, m.Key)
		}
	}
	a.BaseModules = strings.Join(modules, ",")
	if f.Get("modules_form") == "" {
		a.BaseModules = prompt.AllModules // a form without the module choice (older clients)
	} else if a.BaseModules == "" {
		if !a.SkipBasePrompt {
			f.Errors["modules"] = "Choose at least one module, or ignore the base prompt."
		}
		a.BaseModules = prompt.AllModules // kept for when the base prompt is turned back on
	}
	if a.Model != "" && !llm.ValidModelID(a.Model) {
		f.Errors["model"] = "Model IDs look like claude-opus-5-5."
	}
	if !llm.ValidEffort(a.Effort) {
		f.Errors["effort"] = "Choose an effort level."
	} else if m := llm.Lookup(s.catalog(ctx), a.Model); len(m.Efforts) > 0 && !m.SupportsEffort(a.Effort) {
		f.Errors["effort"] = m.DisplayName + " does not support effort \"" + a.Effort + "\"."
	}
	return a
}

func (s *Server) handleAgentDelete(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	a, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	err = s.store.DeleteAgent(r.Context(), id)
	if errors.Is(err, store.ErrBuiltinAgent) {
		s.setFlash(w, r, "error", "\""+a.Name+"\" is a built-in agent and cannot be deleted.")
		s.redirect(w, r, "/agents")
		return
	}
	if errors.Is(err, store.ErrInUse) {
		s.setFlash(w, r, "error", "\""+a.Name+"\" is used by workflow steps. Reassign those steps before deleting it.")
		s.redirect(w, r, "/agents")
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "warn", "agent.deleted", "Agent \""+a.Name+"\" deleted")
	s.setFlash(w, r, "ok", "Agent deleted.")
	s.redirect(w, r, "/agents")
}

// handleAgentClone copies an agent (issue #43) and opens the copy's edit form.
func (s *Server) handleAgentClone(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	a, err := s.store.GetAgent(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	newID, err := s.store.CloneAgent(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	c, err := s.store.GetAgent(r.Context(), newID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "agent.cloned", "Agent \""+a.Name+"\" cloned as \""+c.Name+"\"")
	s.setFlash(w, r, "ok", "Agent cloned as \""+c.Name+"\".")
	s.redirect(w, r, "/agents/"+strconv.FormatInt(newID, 10)+"/edit")
}
