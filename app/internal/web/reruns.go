package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"copperforge/internal/store"
)

// ---- Rerun from a chosen step (issue #94) -------------------------------

type rerunVar struct {
	Name    string
	Value   string
	Choices []string // the workflow's current choices, if it still declares the variable
}

type rerunPage struct {
	Run     store.Run
	Step    store.RunStep
	Earlier []store.RunStep // copied into the new run
	Vars    []rerunVar
	Form    formData
	Problem string
}

// loadRerun loads the run and step named in the path and checks that the
// run can be rerun from that step.
func (s *Server) loadRerun(w http.ResponseWriter, r *http.Request) (rerunPage, bool) {
	id, ok := pathID(r, "id")
	sid, ok2 := pathID(r, "sid")
	if !ok || !ok2 {
		s.notFound(w, r)
		return rerunPage{}, false
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return rerunPage{}, false
	}
	steps, err := s.store.ListRunSteps(r.Context(), id)
	if err != nil {
		s.serverError(w, r, err)
		return rerunPage{}, false
	}
	idx := -1
	for i, st := range steps {
		if st.ID == sid {
			idx = i
		}
	}
	if idx < 0 {
		s.notFound(w, r)
		return rerunPage{}, false
	}
	p := rerunPage{Run: run, Step: steps[idx], Earlier: steps[:idx], Problem: store.RerunProblem(run, steps, idx)}
	defs, _ := s.store.ListVariables(r.Context(), run.WorkflowID)
	choices := map[string][]string{}
	for _, d := range defs {
		choices[d.Name] = d.Choices
	}
	for name, val := range run.Variables {
		p.Vars = append(p.Vars, rerunVar{Name: name, Value: val, Choices: choices[name]})
	}
	sort.Slice(p.Vars, func(i, j int) bool { return p.Vars[i].Name < p.Vars[j].Name })
	v := url.Values{"prompt": {p.Step.Prompt}, "mode": {"edited"}}
	if p.Step.Prompt == "" || p.Step.NoModel() {
		v.Set("mode", "template")
	}
	for _, rv := range p.Vars {
		v.Set("var."+rv.Name, rv.Value)
	}
	p.Form = formData{Values: v, Errors: formErrors{}}
	return p, true
}

func (s *Server) handleRerunForm(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadRerun(w, r)
	if !ok {
		return
	}
	s.page(w, r, http.StatusOK, "rerun", "runs", fmt.Sprintf("Rerun #%d from %s", p.Run.ID, p.Step.Name), p)
}

// handleRerun creates the rerun and opens it.
func (s *Server) handleRerun(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadRerun(w, r)
	if !ok {
		return
	}
	f := newForm(r)
	p.Form = f
	title := fmt.Sprintf("Rerun #%d from %s", p.Run.ID, p.Step.Name)
	if p.Problem != "" {
		s.page(w, r, http.StatusConflict, "rerun", "runs", title, p)
		return
	}
	opts := store.Rerun{SourceRunID: p.Run.ID, FromStepID: p.Step.ID, Vars: map[string]string{}}
	for name, val := range runVariables(f.Values) {
		if old, ok := p.Run.Variables[name]; !ok || old != val {
			opts.Vars[name] = val
		}
	}
	if f.Get("mode") == "edited" && !p.Step.NoModel() {
		prompt := strings.ReplaceAll(f.Get("prompt"), "\r\n", "\n")
		if strings.TrimSpace(prompt) == "" {
			f.Errors["prompt"] = "Enter the prompt, or choose to render the template again."
		}
		opts.Prompt = &prompt
	}
	if f.Errors.any() {
		s.page(w, r, http.StatusUnprocessableEntity, "rerun", "runs", title, p)
		return
	}
	runID, err := s.store.CreateRerun(r.Context(), opts)
	switch {
	case errors.Is(err, store.ErrInvalidVariable):
		f.Errors["vars"] = strings.TrimPrefix(err.Error(), store.ErrInvalidVariable.Error()+": ") + "."
		s.page(w, r, http.StatusUnprocessableEntity, "rerun", "runs", title, p)
		return
	case errors.Is(err, store.ErrWorkflowDisabled):
		p.Problem, _ = disabledMessage(err)
		s.page(w, r, http.StatusConflict, "rerun", "runs", title, p)
		return
	case errors.Is(err, store.ErrInvalidState):
		p.Problem = strings.TrimPrefix(err.Error(), store.ErrInvalidState.Error()+": ")
		s.page(w, r, http.StatusConflict, "rerun", "runs", title, p)
		return
	case err != nil:
		s.storeError(w, r, err)
		return
	}
	edited := ""
	if opts.Prompt != nil {
		edited = " with an edited prompt"
	}
	_ = s.store.AddEvent(r.Context(), runID, "info", "run.created",
		fmt.Sprintf("Run #%d of %s queued (rerun of #%d from step %q%s)", runID, p.Run.WorkflowName, p.Run.ID, p.Step.Name, edited))
	s.engine.Notify()
	s.setFlash(w, r, "ok", fmt.Sprintf("Rerun of #%d queued from step %q.", p.Run.ID, p.Step.Name))
	s.redirect(w, r, fmt.Sprintf("/runs/%d", runID))
}
