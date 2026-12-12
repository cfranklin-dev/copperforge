package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"copperforge/internal/engine"
	"copperforge/internal/prompt"
	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// ---- Workflow list / create / edit --------------------------------------

// workflowsPage is the data of the all-workflows page.
type workflowsPage struct {
	Workflows   []store.Workflow
	ShowBuiltin bool // the "Show built-in workflows" box (issue #137)
	Hidden      int  // built-in workflows left out
}

// handleWorkflows lists every project's workflows. Built-in (global)
// workflows are shown unless ?builtin=0 (issue #137). The form sends the
// box before a hidden builtin=0, so the first value decides: a ticked box
// sends 1, an unticked one only the 0, and no parameter means shown.
func (s *Server) handleWorkflows(w http.ResponseWriter, r *http.Request) {
	wfs, err := s.store.ListWorkflows(r.Context(), 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := workflowsPage{Workflows: wfs, ShowBuiltin: r.URL.Query().Get("builtin") != "0"}
	if !d.ShowBuiltin {
		d.Workflows = nil
		for _, wf := range wfs {
			if wf.IsGlobal() {
				d.Hidden++
				continue
			}
			d.Workflows = append(d.Workflows, wf)
		}
	}
	s.page(w, r, http.StatusOK, "workflows", "workflows", "Workflows", d)
}

type workflowFormExtra struct {
	ID         int64
	Projects   []store.Project
	Blueprints []seed.Blueprint
	Global     bool // a global workflow (issue #122): only the spend cap is editable
}

func withGlobal(x any, global bool) any {
	e := x.(workflowFormExtra)
	e.Global = global
	return e
}

func (s *Server) workflowForm(r *http.Request, v url.Values, id int64) (formData, error) {
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		return formData{}, err
	}
	x := workflowFormExtra{ID: id, Projects: projects}
	if id == 0 {
		x.Blueprints = seed.Blueprints()
	}
	return formData{Values: v, Errors: formErrors{}, Extra: x}, nil
}

func (s *Server) handleWorkflowNew(w http.ResponseWriter, r *http.Request) {
	v := url.Values{"project_id": {r.URL.Query().Get("project_id")}, "blueprint": {"plan-implement-review"}}
	f, err := s.workflowForm(r, v, 0)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	projects := f.Extra.(workflowFormExtra).Projects
	if len(projects) == 0 {
		s.setFlash(w, r, "warn", "Create a project first; workflows belong to a project.")
		s.redirect(w, r, "/projects/new")
		return
	}
	if f.Get("project_id") == "" {
		f.Values.Set("project_id", strconv.FormatInt(projects[0].ID, 10))
	}
	s.page(w, r, http.StatusOK, "workflow_form", "workflows", "New workflow", f)
}

func (s *Server) handleWorkflowEdit(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	v := url.Values{"project_id": {strconv.FormatInt(wf.ProjectID, 10)}, "name": {wf.Name}, "description": {wf.Description},
		"cost_cap": {usdValue(wf.CostCapUSD)}}
	f, err := s.workflowForm(r, v, wf.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f.Extra = withGlobal(f.Extra, wf.IsGlobal())
	s.page(w, r, http.StatusOK, "workflow_form", "workflows", "Edit "+wf.Name, f)
}

func (s *Server) handleWorkflowSave(w http.ResponseWriter, r *http.Request) {
	var id int64
	if r.PathValue("id") != "" {
		var ok bool
		if id, ok = pathID(r, "id"); !ok {
			s.notFound(w, r)
			return
		}
	}
	_ = r.ParseForm()
	global := false
	if id > 0 {
		cur, err := s.store.GetWorkflow(r.Context(), id)
		if err != nil {
			s.storeError(w, r, err)
			return
		}
		if global = cur.IsGlobal(); global {
			// Issue #122: only the spend cap of a global workflow is editable.
			r.PostForm.Set("name", cur.Name)
			r.PostForm.Set("description", cur.Description)
			r.PostForm.Set("project_id", strconv.FormatInt(cur.ProjectID, 10))
		}
	}
	f, err := s.workflowForm(r, r.PostForm, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f.Extra = withGlobal(f.Extra, global)
	wf := store.Workflow{
		ID:          id,
		Name:        f.text("name", "Name", true, 100),
		Description: f.text("description", "Description", false, 2000),
		CostCapUSD:  f.usd("cost_cap", "The spend cap"),
	}
	wf.ProjectID, _ = strconv.ParseInt(f.Get("project_id"), 10, 64)
	if _, err := s.store.GetProject(r.Context(), wf.ProjectID); err != nil {
		f.Errors["project_id"] = "Choose a project."
	}

	// New workflows may start from a blueprint (built-in agents only).
	var steps []store.Step
	if id == 0 {
		bp, ok := seed.FindBlueprint(f.Get("blueprint"))
		if !ok {
			f.Errors["blueprint"] = "Choose a template."
		}
		if ok {
			var err error
			steps, err = s.blueprintSteps(r.Context(), bp)
			if err != nil {
				s.serverError(w, r, err)
				return
			}
		}
	}

	title := "New workflow"
	if id > 0 {
		title = "Edit workflow"
	}
	if f.Errors.any() {
		s.page(w, r, http.StatusUnprocessableEntity, "workflow_form", "workflows", title, f)
		return
	}
	if id > 0 {
		err = s.store.UpdateWorkflow(r.Context(), wf)
	} else {
		id, err = s.store.CreateWorkflow(r.Context(), wf, steps)
	}
	if errors.Is(err, store.ErrConflict) {
		f.Errors["name"] = "This project already has a workflow with that name."
		s.page(w, r, http.StatusUnprocessableEntity, "workflow_form", "workflows", title, f)
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "workflow.saved", "Workflow \""+wf.Name+"\" saved")
	s.setFlash(w, r, "ok", "Workflow saved.")
	s.redirect(w, r, "/workflows/"+strconv.FormatInt(id, 10))
}

func (s *Server) handleWorkflowDelete(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.editableWorkflow(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteWorkflow(r.Context(), wf.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "warn", "workflow.deleted", "Workflow \""+wf.Name+"\" deleted")
	s.setFlash(w, r, "ok", "Workflow deleted.")
	s.redirect(w, r, "/projects/"+strconv.FormatInt(wf.ProjectID, 10)+"/workflows")
}

// handleWorkflowClone copies a workflow with its steps and variables into the
// same project (issue #43) and opens the copy.
func (s *Server) handleWorkflowClone(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	if wf.IsInternal() { // its step runs a built-in profile, which only Copperforge starts (issue #122)
		s.errorPage(w, r, http.StatusConflict, "Internal workflows cannot be cloned.")
		return
	}
	newID, err := s.store.CloneWorkflow(r.Context(), wf.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	c, err := s.store.GetWorkflow(r.Context(), newID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "workflow.cloned", "Workflow \""+wf.Name+"\" cloned as \""+c.Name+"\"")
	s.setFlash(w, r, "ok", "Workflow cloned as \""+c.Name+"\". Its webhook is off.")
	s.redirect(w, r, "/workflows/"+strconv.FormatInt(newID, 10))
}

func (s *Server) loadWorkflow(w http.ResponseWriter, r *http.Request) (store.Workflow, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return store.Workflow{}, false
	}
	wf, err := s.store.GetWorkflow(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return store.Workflow{}, false
	}
	return wf, true
}

// ---- Workflow detail and step editor ------------------------------------

type stepView struct {
	store.Step
	Problem string // template validation problem, if any
}

type stepsData struct {
	Workflow  store.Workflow
	Steps     []stepView
	Agents    []store.Agent
	Workflows []store.Workflow // the project's other workflows, for workflows steps (issue #48)
	// SubProblems says why a workflow cannot run as a sub-workflow, by ID.
	SubProblems map[int64]string
	Vars        []store.Variable // workflow variables
	Variables   any              // insertable template expressions
	EditID      int64            // step being edited inline
	Form        formData         // add-step or edit-step form
	Valid       bool             // all step templates valid
}

type workflowDetail struct {
	stepsData
	VarEditID int64    // variable being edited
	VarForm   formData // add-variable or edit-variable form
	Extra     any      // filled by later features (run form, webhooks, recent runs)
}

type templateVar = struct{ Expr, Help string }

// templateVars lists the insertable expressions, including the workflow's
// own variables.
func templateVars(vars []store.Variable) []templateVar {
	out := append([]templateVar{}, prompt.Variables[:1]...)
	for _, v := range vars {
		help := "Variable " + v.Name
		if v.Description != "" {
			help += ": " + v.Description
		}
		out = append(out, templateVar{Expr: prompt.VarExpr(v.Name), Help: help})
	}
	return append(out, prompt.Variables[1:]...)
}

func variableNames(vars []store.Variable) []string {
	names := make([]string, len(vars))
	for i, v := range vars {
		names[i] = v.Name
	}
	return names
}

// stepProblem validates a step's template and condition.
func stepProblem(st store.Step, earlier, vars []string) string {
	if err := validateStepTemplate(st, earlier, vars); err != nil {
		return err.Error()
	}
	if err := prompt.ValidateCondition(st.Condition, earlier, vars); err != nil {
		return "condition: " + err.Error()
	}
	return ""
}

// validateStepTemplate checks a step's template. Steps that call no model
// may leave theirs (a commit message or ticket note) empty.
func validateStepTemplate(st store.Step, earlier, vars []string) error {
	if st.NoModel() && strings.TrimSpace(st.PromptTemplate) == "" {
		return nil
	}
	return prompt.ValidateWith(st.PromptTemplate, earlier, vars)
}

func (s *Server) stepsData(r *http.Request, wf store.Workflow) (stepsData, error) {
	steps, err := s.store.ListSteps(r.Context(), wf.ID)
	if err != nil {
		return stepsData{}, err
	}
	agents, err := s.store.ListAgents(r.Context())
	if err != nil {
		return stepsData{}, err
	}
	vars, err := s.store.ListVariables(r.Context(), wf.ID)
	if err != nil {
		return stepsData{}, err
	}
	wfs, err := s.store.ListWorkflows(r.Context(), wf.ProjectID)
	if err != nil {
		return stepsData{}, err
	}
	d := stepsData{Workflow: wf, Agents: agents, Vars: vars, Variables: templateVars(vars), Valid: len(steps) > 0,
		Form: formData{Values: url.Values{}, Errors: formErrors{}}}
	d.SubProblems = map[int64]string{}
	for _, o := range wfs {
		if o.ID == wf.ID {
			continue
		}
		d.Workflows = append(d.Workflows, o)
		osteps, err := s.store.ListSteps(r.Context(), o.ID)
		if err != nil {
			return stepsData{}, err
		}
		for _, st := range osteps {
			switch {
			case st.RequiresApproval:
				d.SubProblems[o.ID] = fmt.Sprintf("its step %q requires approval", st.Name)
			case st.IsWorkflows():
				d.SubProblems[o.ID] = fmt.Sprintf("its step %q runs sub-workflows itself", st.Name)
			}
		}
	}
	names := variableNames(vars)
	var earlier []string
	for _, st := range steps {
		v := stepView{Step: st}
		if v.Problem = stepProblem(st, earlier, names); v.Problem != "" {
			d.Valid = false
		}
		d.Steps = append(d.Steps, v)
		earlier = append(earlier, st.Name)
	}
	return d, nil
}

func (s *Server) handleWorkflow(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	editVar, _ := strconv.ParseInt(r.URL.Query().Get("var"), 10, 64)
	s.workflowPage(w, r, http.StatusOK, wf, func(d *workflowDetail) {
		for _, v := range d.Vars {
			if v.ID == editVar {
				d.VarEditID = v.ID
				d.VarForm.Values = variableValues(v)
			}
		}
	})
}

// workflowPage renders the workflow page; adjust may fill in form state.
func (s *Server) workflowPage(w http.ResponseWriter, r *http.Request, status int, wf store.Workflow, adjust func(*workflowDetail)) {
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	detail := workflowDetail{stepsData: d, VarForm: formData{Values: url.Values{}, Errors: formErrors{}}}
	detail.Extra = s.workflowExtra(r, wf)
	if adjust != nil {
		adjust(&detail)
	}
	s.page(w, r, status, "workflow", "workflows", wf.Name, detail)
}

// renderSteps re-renders the steps section after a change.
func (s *Server) renderSteps(w http.ResponseWriter, r *http.Request, status int, d stepsData) {
	s.fragment(w, r, status, "workflow", "steps", d)
}

func (s *Server) stepFromForm(f formData, d stepsData, editID int64) store.Step {
	st := store.Step{
		ID:               editID,
		WorkflowID:       d.Workflow.ID,
		Name:             f.text("name", "Step name", true, 80),
		Kind:             f.Get("kind"),
		RequiresApproval: f.checked("requires_approval"),
		Condition:        f.text("condition", "Condition", false, prompt.MaxCondition),
		RepoAccess:       f.Get("repo_access"),
		Batch:            f.checked("batch"),
		NodeTools:        f.checked("node_tools"),
	}
	switch st.Kind {
	case "", store.StepAgent:
		st.Kind = store.StepAgent
	case store.StepCommit, store.StepMerge, store.StepCloseTicket, store.StepWorkflows:
	case store.StepTest:
		f.Errors["kind"] = "Test steps were removed with sandboxes (issue #128); delete this step."
	default:
		f.Errors["kind"] = "Choose a step type."
	}
	if st.IsWorkflows() {
		st.SubWorkflows = subWorkflowsFromForm(f, d)
	}
	if st.Batch && (st.NoModel() || st.RepoAccess != "") {
		st.Batch = false // only single-turn agent steps can batch (issue #61)
	}
	// A commit or merge step's template is its commit message, a close-ticket
	// step's is its note and a workflows step's is its sub-workflows' input;
	// all may be empty.
	st.PromptTemplate = f.text("prompt_template", "Prompt template", !st.NoModel(), 200000)
	switch st.RepoAccess {
	case "", store.RepoRead, store.RepoWrite:
	default:
		f.Errors["repo_access"] = "Choose a repository access level."
	}
	if strings.ContainsAny(st.Name, "\"`{}") {
		f.Errors["name"] = "Step names cannot contain quotes or braces (they are referenced as {{step \"Name\"}})."
	}
	st.AgentID, _ = strconv.ParseInt(f.Get("agent_id"), 10, 64)
	if st.NoModel() {
		st.AgentID, st.RepoAccess, st.NodeTools = 0, "", false // these steps call no model
	} else {
		if st.NodeTools && st.RepoAccess == "" {
			f.Errors["node_tools"] = "Dev node tools need repository access: an agent fixes what it finds in the repository."
		}
		found := false
		for _, a := range d.Agents {
			if a.ID == st.AgentID {
				found = true
			}
		}
		if !found {
			f.Errors["agent_id"] = "Choose an agent."
		}
	}
	// Templates may only reference steps that run before this one.
	var earlier []string
	for _, existing := range d.Steps {
		if existing.ID == editID {
			break
		}
		earlier = append(earlier, existing.Name)
	}
	vars := variableNames(d.Vars)
	if _, bad := f.Errors["prompt_template"]; !bad {
		if err := validateStepTemplate(st, earlier, vars); err != nil {
			f.Errors["prompt_template"] = "Template error: " + err.Error()
		}
	}
	if _, bad := f.Errors["condition"]; !bad {
		if err := prompt.ValidateCondition(st.Condition, earlier, vars); err != nil {
			f.Errors["condition"] = "Condition error: " + err.Error()
		}
	}
	return st
}

func (s *Server) handleStepCreate(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.editableWorkflow(w, r)
	if !ok {
		return
	}
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f := newForm(r)
	st := s.stepFromForm(f, d, 0)
	if !f.Errors.any() {
		_, err = s.store.CreateStep(r.Context(), st)
		if errors.Is(err, store.ErrConflict) {
			f.Errors["name"] = "Another step already uses this name."
		} else if err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	if f.Errors.any() {
		d.Form = f
		s.renderSteps(w, r, http.StatusUnprocessableEntity, d)
		return
	}
	s.afterStepChange(w, r, wf, "Step \""+st.Name+"\" added.")
}

func (s *Server) loadStep(w http.ResponseWriter, r *http.Request) (store.Workflow, store.Step, bool) {
	wf, ok := s.editableWorkflow(w, r)
	if !ok {
		return wf, store.Step{}, false
	}
	sid, ok := pathID(r, "sid")
	if !ok {
		s.notFound(w, r)
		return wf, store.Step{}, false
	}
	st, err := s.store.GetStep(r.Context(), wf.ID, sid)
	if err != nil {
		s.storeError(w, r, err)
		return wf, st, false
	}
	return wf, st, true
}

// handleStepEdit switches one step into inline edit mode.
func (s *Server) handleStepEdit(w http.ResponseWriter, r *http.Request) {
	wf, st, ok := s.loadStep(w, r)
	if !ok {
		return
	}
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.EditID = st.ID
	d.Form = formData{Values: url.Values{
		"name": {st.Name}, "agent_id": {strconv.FormatInt(st.AgentID, 10)},
		"prompt_template": {st.PromptTemplate}, "requires_approval": {strconv.FormatBool(st.RequiresApproval)},
		"condition": {st.Condition}, "repo_access": {st.RepoAccess}, "kind": {st.Kind},
		"sub_workflows": {st.SubWorkflows},
	}, Errors: formErrors{}}
	if st.Batch {
		d.Form.Values.Set("batch", "on")
	}
	if st.NodeTools {
		d.Form.Values.Set("node_tools", "on")
	}
	s.renderSteps(w, r, http.StatusOK, d)
}

func (s *Server) handleStepsView(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderSteps(w, r, http.StatusOK, d)
}

func (s *Server) handleStepUpdate(w http.ResponseWriter, r *http.Request) {
	wf, existing, ok := s.loadStep(w, r)
	if !ok {
		return
	}
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f := newForm(r)
	st := s.stepFromForm(f, d, existing.ID)
	if !f.Errors.any() {
		err = s.store.UpdateStep(r.Context(), st)
		if errors.Is(err, store.ErrConflict) {
			f.Errors["name"] = "Another step already uses this name."
		} else if err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	if f.Errors.any() {
		d.EditID = existing.ID
		d.Form = f
		s.renderSteps(w, r, http.StatusUnprocessableEntity, d)
		return
	}
	s.afterStepChange(w, r, wf, "Step \""+st.Name+"\" saved.")
}

func (s *Server) handleStepMove(w http.ResponseWriter, r *http.Request) {
	wf, st, ok := s.loadStep(w, r)
	if !ok {
		return
	}
	delta := 1
	if r.URL.Query().Get("dir") == "up" {
		delta = -1
	}
	if err := s.store.MoveStep(r.Context(), wf.ID, st.ID, delta); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.afterStepChange(w, r, wf, "")
}

func (s *Server) handleStepDelete(w http.ResponseWriter, r *http.Request) {
	wf, st, ok := s.loadStep(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteStep(r.Context(), wf.ID, st.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.afterStepChange(w, r, wf, "Step \""+st.Name+"\" removed.")
}

func (s *Server) afterStepChange(w http.ResponseWriter, r *http.Request, wf store.Workflow, msg string) {
	d, err := s.stepsData(r, wf)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if msg != "" {
		s.toast(w, msg)
	}
	s.renderSteps(w, r, http.StatusOK, d)
}

// workflowExtra returns the run form data and recent runs for the workflow page.
func (s *Server) workflowExtra(r *http.Request, wf store.Workflow) any {
	recent, err := s.store.ListRuns(r.Context(), store.RunFilter{WorkflowID: wf.ID, Limit: 10})
	if err != nil {
		s.log.Error("list recent runs", "err", err)
	}
	return workflowRuns{Recent: recent, Webhook: s.webhookPanel(r, wf), Schedule: s.schedulePanel(r, wf)}
}

// subWorkflowsFromForm reads a workflows step's chosen workflows (issue #48):
// other workflows of the project that can run unattended, without approval
// gates or workflows steps of their own. It stores them back in the form as
// a comma-separated list for re-rendering.
func subWorkflowsFromForm(f formData, d stepsData) string {
	var ids []string
	for _, v := range f.Values["sub_workflows"] {
		for _, part := range strings.Split(v, ",") {
			if part = strings.TrimSpace(part); part != "" {
				ids = append(ids, part)
			}
		}
	}
	list := strings.Join(ids, ",")
	f.Values.Set("sub_workflows", list)
	parsed, err := engine.ParseWorkflowIDs(list)
	if err != nil || len(parsed) == 0 {
		f.Errors["sub_workflows"] = "Choose at least one workflow to run."
		return list
	}
	for _, id := range parsed {
		var found *store.Workflow
		for i := range d.Workflows {
			if d.Workflows[i].ID == id {
				found = &d.Workflows[i]
			}
		}
		if found == nil {
			f.Errors["sub_workflows"] = "Choose other workflows of this project."
			return list
		}
		if p := d.SubProblems[id]; p != "" {
			f.Errors["sub_workflows"] = found.Name + " cannot run as a sub-workflow: " + p + "."
			return list
		}
	}
	return list
}
