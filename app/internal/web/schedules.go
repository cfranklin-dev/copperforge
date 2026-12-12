package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/schedule"
	"copperforge/internal/store"
)

// ---- Scheduled trigger on the workflow page (issue #90) -----------------

type schedulePanel struct {
	Workflow store.Workflow
	Schedule *store.Schedule // nil = none yet
	Describe string          // human-readable spec
	Vars     []store.Variable
	Form     formData // edit form: mode, hours, at, cron, input, var.<name>
	Open     bool     // show the form expanded
}

// scheduleForm fills the form from a schedule, or with defaults.
func scheduleForm(sch *store.Schedule, vars []store.Variable) formData {
	v := url.Values{"mode": {"daily"}, "hours": {"24"}, "at": {"03:00"}, "cron": {"0 3 * * 1"}}
	for _, d := range vars {
		v.Set("var."+d.Name, d.Default)
	}
	if sch != nil {
		if spec, err := schedule.Parse(sch.Spec); err == nil {
			v.Set("mode", spec.Mode())
			switch spec.Mode() {
			case "every":
				v.Set("hours", strconv.Itoa(spec.Hours()))
			case "daily":
				v.Set("at", spec.Clock())
			default:
				v.Set("cron", spec.String())
			}
		}
		v.Set("input", sch.Input)
		for name, val := range sch.Variables {
			v.Set("var."+name, val)
		}
	}
	return formData{Values: v, Errors: formErrors{}}
}

func (s *Server) schedulePanel(r *http.Request, wf store.Workflow) schedulePanel {
	p := schedulePanel{Workflow: wf}
	vars, err := s.store.ListVariables(r.Context(), wf.ID)
	if err != nil {
		s.log.Error("schedule panel: variables", "err", err)
	}
	p.Vars = vars
	if sch, err := s.store.GetSchedule(r.Context(), wf.ID); err == nil {
		p.Schedule = &sch
		if spec, err := schedule.Parse(sch.Spec); err == nil {
			p.Describe = spec.Describe()
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		s.log.Error("schedule panel: load", "err", err)
	}
	p.Form = scheduleForm(p.Schedule, vars)
	return p
}

func (s *Server) renderSchedule(w http.ResponseWriter, r *http.Request, status int, p schedulePanel) {
	s.fragment(w, r, status, "workflow", "schedule-panel", p)
}

// specFromForm builds the schedule spec from the picker fields.
func specFromForm(f formData) (schedule.Spec, bool) {
	var text, field string
	switch f.Get("mode") {
	case "every":
		text, field = "every "+strings.TrimSpace(f.Get("hours"))+"h", "hours"
	case "daily":
		text, field = "daily "+strings.TrimSpace(f.Get("at")), "at"
	case "cron":
		text, field = f.text("cron", "Cron expression", true, 200), "cron"
	default:
		f.Errors["mode"] = "Choose how often the workflow runs."
		return schedule.Spec{}, false
	}
	spec, err := schedule.Parse(text)
	if err != nil {
		f.Errors[field] = strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + "."
		return schedule.Spec{}, false
	}
	return spec, true
}

// handleScheduleSave creates or replaces the workflow's schedule.
func (s *Server) handleScheduleSave(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	p := s.schedulePanel(r, wf)
	f := newForm(r)
	p.Form, p.Open = f, true
	spec, specOK := specFromForm(f)
	input := f.text("input", "Run input", false, 200000)
	vars := runVariables(f.Values)
	if _, err := store.ResolveVariables(p.Vars, vars); err != nil {
		f.Errors["vars"] = strings.TrimPrefix(err.Error(), store.ErrInvalidVariable.Error()+": ") + "."
	}
	if !specOK || f.Errors.any() {
		s.renderSchedule(w, r, http.StatusUnprocessableEntity, p)
		return
	}
	enabled := p.Schedule == nil || p.Schedule.Enabled
	sch := store.Schedule{WorkflowID: wf.ID, Spec: spec.String(), Input: input, Variables: vars, Enabled: enabled}
	if enabled {
		next := spec.Next(time.Now())
		sch.NextRunAt = &next
	}
	if err := s.store.SaveSchedule(r.Context(), sch); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "schedule.saved",
		fmt.Sprintf("Schedule for %s set to %s", wf.Name, spec.Describe()))
	s.toast(w, "Schedule saved.")
	s.renderSchedule(w, r, http.StatusOK, s.schedulePanel(r, wf))
}

// handleScheduleToggle pauses or resumes the schedule. Resuming fires next at
// the first slot after now, never for slots missed while paused.
func (s *Server) handleScheduleToggle(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	sch, err := s.store.GetSchedule(r.Context(), wf.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	enable := !sch.Enabled
	var next *time.Time
	if enable {
		spec, err := schedule.Parse(sch.Spec)
		if err != nil {
			s.toast(w, "The saved schedule is invalid; save it again first.")
			s.renderSchedule(w, r, http.StatusUnprocessableEntity, s.schedulePanel(r, wf))
			return
		}
		n := spec.Next(time.Now())
		next = &n
	}
	if err := s.store.SetScheduleEnabled(r.Context(), wf.ID, enable, next); err != nil {
		s.storeError(w, r, err)
		return
	}
	state := "paused"
	if enable {
		state = "resumed"
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "schedule.toggled", fmt.Sprintf("Schedule for %s %s", wf.Name, state))
	s.toast(w, "Schedule "+state+".")
	s.renderSchedule(w, r, http.StatusOK, s.schedulePanel(r, wf))
}

// handleScheduleDelete removes the schedule.
func (s *Server) handleScheduleDelete(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteSchedule(r.Context(), wf.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "schedule.deleted", "Schedule removed from "+wf.Name)
	s.toast(w, "Schedule removed.")
	s.renderSchedule(w, r, http.StatusOK, s.schedulePanel(r, wf))
}
