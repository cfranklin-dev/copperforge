package web

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"copperforge/internal/store"
)

// ---- Workflow variables (issue #15) ------------------------------------

// varField is the form field carrying a variable's value on the run form.
const varField = "var."

func variableValues(v store.Variable) url.Values {
	return url.Values{"name": {v.Name}, "default": {v.Default}, "description": {v.Description},
		"choices": {strings.Join(v.Choices, ", ")}}
}

// variableFromForm reads and validates the variable form.
func variableFromForm(f formData, wfID, id int64) store.Variable {
	v := store.Variable{
		ID:          id,
		WorkflowID:  wfID,
		Name:        f.text("name", "Name", true, 64),
		Default:     f.text("default", "Default value", false, store.MaxVariableValue),
		Description: f.text("description", "Description", false, 500),
	}
	if v.Name != "" && !store.ValidVariableName(v.Name) {
		f.Errors["name"] = "Use letters, digits and underscores, starting with a letter or underscore (it is used as {{.Vars." + "name}})."
	}
	seen := map[string]bool{}
	for _, c := range strings.Split(f.text("choices", "Choices", false, 5000), ",") {
		if c = strings.TrimSpace(c); c != "" && !seen[c] {
			seen[c] = true
			v.Choices = append(v.Choices, c)
		}
	}
	if len(v.Choices) > 0 {
		if v.Default == "" {
			v.Default = v.Choices[0]
			f.Values.Set("default", v.Default)
		} else if !v.Allows(v.Default) {
			f.Errors["default"] = "The default must be one of the choices."
		}
	}
	return v
}

func (s *Server) handleVariableSave(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.editableWorkflow(w, r)
	if !ok {
		return
	}
	var id int64
	if r.PathValue("vid") != "" {
		if id, ok = pathID(r, "vid"); !ok {
			s.notFound(w, r)
			return
		}
		if _, err := s.store.GetVariable(r.Context(), wf.ID, id); err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	f := newForm(r)
	v := variableFromForm(f, wf.ID, id)
	if !f.Errors.any() {
		var err error
		if id > 0 {
			err = s.store.UpdateVariable(r.Context(), v)
		} else {
			_, err = s.store.CreateVariable(r.Context(), v)
		}
		switch {
		case errors.Is(err, store.ErrConflict):
			f.Errors["name"] = "This workflow already has a variable with that name."
		case errors.Is(err, store.ErrInvalidVariable):
			f.Errors["name"] = strings.TrimPrefix(err.Error(), store.ErrInvalidVariable.Error()+": ")
		case err != nil:
			s.storeError(w, r, err)
			return
		}
	}
	if f.Errors.any() {
		s.workflowPage(w, r, http.StatusUnprocessableEntity, wf, func(d *workflowDetail) {
			d.VarEditID, d.VarForm = id, f
		})
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "workflow.variable_saved", "Variable "+v.Name+" of workflow \""+wf.Name+"\" saved")
	s.setFlash(w, r, "ok", "Variable "+v.Name+" saved.")
	s.redirect(w, r, "/workflows/"+strconv.FormatInt(wf.ID, 10)+"#variables")
}

func (s *Server) handleVariableDelete(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.editableWorkflow(w, r)
	if !ok {
		return
	}
	id, ok := pathID(r, "vid")
	if !ok {
		s.notFound(w, r)
		return
	}
	v, err := s.store.GetVariable(r.Context(), wf.ID, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.store.DeleteVariable(r.Context(), wf.ID, id); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "warn", "workflow.variable_deleted", "Variable "+v.Name+" of workflow \""+wf.Name+"\" removed")
	s.setFlash(w, r, "ok", "Variable "+v.Name+" removed. Steps that use it now need attention.")
	s.redirect(w, r, "/workflows/"+strconv.FormatInt(wf.ID, 10)+"#variables")
}

// runVariables collects the variable values submitted with the run form.
func runVariables(form url.Values) map[string]string {
	out := map[string]string{}
	for k, vals := range form {
		if name, ok := strings.CutPrefix(k, varField); ok && len(vals) > 0 {
			out[name] = strings.TrimSpace(vals[0])
		}
	}
	return out
}
