package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// Global workflows (issue #122): Quick bug fix and Quick feature are
// defined once in seed.GlobalWorkflows and every project has one row per
// key, synced from the definition at startup and when the project is
// created. The rows keep runs, triggers, webhooks, schedules and
// spend caps per project; their steps, variables, name and description
// cannot be changed and the rows cannot be deleted, only disabled for the
// project. Clone one for a project-specific variant.

// syncGlobalWorkflows brings every project's global workflows in line with
// their definitions. It returns how many rows it created, adopted or
// updated; a project that fails is logged to its log and the others are
// still synced, and the errors are joined.
func (s *Server) syncGlobalWorkflows(ctx context.Context) (int, error) {
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return 0, err
	}
	total := 0
	var errs []error
	for _, p := range projects {
		_, n, err := s.ensureGlobalWorkflows(ctx, p.ID)
		total += n
		// Not GlobalBuild (issue #125): it has no legacy copies to adopt,
		// and adopting would hide a user's own workflow of that name.
		for _, key := range []string{store.GlobalResolve, store.GlobalDocs} {
			if err != nil {
				break
			}
			var k int
			_, _, k, err = s.ensureInternal(ctx, p.ID, key, false)
			total += k
		}
		if err != nil {
			_ = s.store.AddProjectEvent(ctx, p.ID, "warn", "workflow.seed_failed", fmt.Sprintf("Built-in workflows were not synced: %v", err))
			errs = append(errs, fmt.Errorf("project %d: %w", p.ID, err))
		}
	}
	return total, errors.Join(errs...)
}

// ensureGlobalWorkflows gives a project its global workflows and syncs
// their steps, name and description to the definitions. A global workflow
// that does not exist yet adopts the project's unedited copy of the issue
// #74 quick workflow (seed.GlobalWorkflow.Legacy, no variables), so its
// runs, webhook and ticket triggers stay; otherwise a new row is created
// (named "<name> (built-in)" when an edited workflow holds the name), and
// tickets of its type start it unless the project already maps that type
// to a workflow. Rows are created once: a disabled global workflow stays
// disabled, and nothing is recreated. It returns the global workflows' IDs
// by key and how many rows changed.
func (s *Server) ensureGlobalWorkflows(ctx context.Context, projectID int64) (map[string]int64, int, error) {
	ids := map[string]int64{}
	changed := 0
	wfs, err := s.store.ListWorkflows(ctx, projectID)
	if err != nil {
		return ids, 0, err
	}
	for _, g := range seed.GlobalWorkflows() {
		bp := g.Blueprint
		steps, err := s.blueprintSteps(ctx, bp)
		if err != nil {
			return ids, changed, err
		}
		if wf, ok := findGlobal(wfs, g.Key); ok {
			n, err := s.syncGlobal(ctx, wf, wfs, bp, steps)
			changed += n
			if err != nil {
				return ids, changed, err
			}
			ids[g.Key] = wf.ID
			continue
		}
		id, err := s.adoptGlobal(ctx, wfs, g, steps)
		if err != nil {
			return ids, changed, err
		}
		if id == 0 {
			wf := store.Workflow{ProjectID: projectID, Name: freeName(wfs, bp.Name), Description: bp.Description, GlobalKey: g.Key}
			if id, err = s.store.CreateWorkflow(ctx, wf, steps); err != nil {
				return ids, changed, fmt.Errorf("create global workflow %q: %w", bp.Name, err)
			}
			_ = s.store.AddProjectEvent(ctx, projectID, "info", "workflow.created",
				fmt.Sprintf("Built-in workflow %q added (shared by every project; disable it here if this project should not use it)", wf.Name))
			if err := s.defaultTicketTrigger(ctx, projectID, g.TicketType, id, wf.Name); err != nil {
				return ids, changed, err
			}
		}
		changed++
		ids[g.Key] = id
		if wfs, err = s.store.ListWorkflows(ctx, projectID); err != nil {
			return ids, changed, err
		}
	}
	return ids, changed, nil
}

func findGlobal(wfs []store.Workflow, key string) (store.Workflow, bool) {
	for _, wf := range wfs {
		if wf.GlobalKey == key {
			return wf, true
		}
	}
	return store.Workflow{}, false
}

// nameTaken reports whether a workflow other than except is named name.
func nameTaken(wfs []store.Workflow, name string, except int64) bool {
	for _, wf := range wfs {
		if wf.ID != except && strings.EqualFold(wf.Name, name) {
			return true
		}
	}
	return false
}

// freeName is name, or "<name> (built-in)" when a workflow holds name.
func freeName(wfs []store.Workflow, name string) string {
	if nameTaken(wfs, name, 0) {
		return name + " (built-in)"
	}
	return name
}

// syncGlobal updates a global workflow whose steps, name or description
// differ from its definition.
func (s *Server) syncGlobal(ctx context.Context, wf store.Workflow, wfs []store.Workflow, bp seed.Blueprint, steps []store.Step) (int, error) {
	n := 0
	cur, err := s.store.ListSteps(ctx, wf.ID)
	if err != nil {
		return 0, err
	}
	if !sameSteps(cur, steps) {
		if err := s.store.ReplaceSteps(ctx, wf.ID, steps); err != nil {
			return 0, err
		}
		_ = s.store.AddProjectEvent(ctx, wf.ProjectID, "info", "workflow.upgraded",
			fmt.Sprintf("Built-in workflow %q updated to the current steps", wf.Name))
		n = 1
	}
	name := wf.Name
	if !strings.EqualFold(name, bp.Name) && !nameTaken(wfs, bp.Name, wf.ID) {
		name = bp.Name
	}
	if name != wf.Name || wf.Description != bp.Description {
		if err := s.store.SyncGlobalWorkflow(ctx, wf.ID, name, bp.Description); err != nil {
			return n, err
		}
		n = 1
	}
	return n, nil
}

// adoptGlobal turns the project's unedited copy of g's legacy workflow (or
// of its current definition) into the global workflow, with the current
// steps, and returns its ID, or 0 when there is none.
func (s *Server) adoptGlobal(ctx context.Context, wfs []store.Workflow, g seed.GlobalWorkflow, steps []store.Step) (int64, error) {
	names := []string{g.Blueprint.Name}
	for _, l := range g.Legacy {
		names = append(names, l.Name)
	}
	unedited := func(cur []store.Step, name string) bool {
		if sameShape(cur, g.Blueprint) {
			return true
		}
		for _, l := range g.Legacy {
			if strings.EqualFold(l.Name, name) && sameShape(cur, l) {
				return true
			}
		}
		return false
	}
	for _, wf := range wfs {
		if wf.IsGlobal() || !nameIn(wf.Name, names) {
			continue
		}
		cur, err := s.store.ListSteps(ctx, wf.ID)
		if err != nil {
			return 0, err
		}
		vars, err := s.store.ListVariables(ctx, wf.ID)
		if err != nil {
			return 0, err
		}
		if len(vars) > 0 || !unedited(cur, wf.Name) {
			_ = s.store.AddProjectEvent(ctx, wf.ProjectID, "info", "workflow.not_adopted",
				fmt.Sprintf("Workflow %q was edited, so it stays this project's own workflow; the built-in %q was added next to it. Ticket triggers still start %q.", wf.Name, g.Blueprint.Name, wf.Name))
			continue
		}
		name := g.Blueprint.Name
		if nameTaken(wfs, name, wf.ID) {
			name = wf.Name
		}
		if err := s.store.SetWorkflowGlobal(ctx, wf.ID, g.Key, name, g.Blueprint.Description); err != nil {
			return 0, err
		}
		if err := s.store.ReplaceSteps(ctx, wf.ID, steps); err != nil {
			return 0, err
		}
		_ = s.store.AddProjectEvent(ctx, wf.ProjectID, "info", "workflow.adopted",
			fmt.Sprintf("Workflow %q is now the built-in %q, shared by every project; its runs and triggers are kept", wf.Name, name))
		return wf.ID, nil
	}
	return 0, nil
}

func nameIn(name string, names []string) bool {
	for _, n := range names {
		if strings.EqualFold(name, n) {
			return true
		}
	}
	return false
}

// sameShape reports whether steps are an unedited copy of bp: the same step
// names, kinds, templates, repository access and approval gates, and no
// other settings. Agents are ignored (the issue #122 rework moved them).
func sameShape(steps []store.Step, bp seed.Blueprint) bool {
	if len(steps) != len(bp.Steps) {
		return false
	}
	for i, st := range steps {
		b := bp.Steps[i]
		kind := b.Kind
		if kind == "" {
			kind = store.StepAgent
		}
		if st.Name != b.Name || stepKindOf(st) != kind || st.PromptTemplate != b.Template || st.RepoAccess != b.RepoAccess ||
			st.RequiresApproval != b.Approval || st.Condition != "" || st.Batch || st.NodeTools != b.NodeTools || st.SubWorkflows != "" ||
			st.Command != "" || st.AllowFailure {
			return false
		}
	}
	return true
}

// defaultTicketTrigger makes tickets of typ start workflow id, unless the
// project already maps typ to a workflow.
func (s *Server) defaultTicketTrigger(ctx context.Context, projectID int64, typ string, id int64, name string) error {
	if typ == "" {
		return nil
	}
	cur, err := s.store.TicketTriggers(ctx, projectID)
	if err != nil {
		return err
	}
	if _, ok := cur[typ]; ok {
		return nil
	}
	m := map[string]int64{typ: id}
	for t, tr := range cur {
		m[t] = tr.WorkflowID
	}
	if err := s.store.SetTicketTriggers(ctx, projectID, m); err != nil {
		return err
	}
	_ = s.store.AddProjectEvent(ctx, projectID, "info", "tickets.triggers", fmt.Sprintf("Default ticket trigger: %s → %s", typ, name))
	return nil
}

// sameSteps reports whether two step lists are the same workflow: names,
// kinds, agents, templates and every setting.
func sameSteps(a, b []store.Step) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x.Name != y.Name || stepKindOf(x) != stepKindOf(y) || x.PromptTemplate != y.PromptTemplate || x.RepoAccess != y.RepoAccess ||
			x.RequiresApproval != y.RequiresApproval || x.Condition != y.Condition || x.Batch != y.Batch || x.NodeTools != y.NodeTools ||
			x.SubWorkflows != y.SubWorkflows || x.Command != y.Command || x.AllowFailure != y.AllowFailure {
			return false
		}
		if !x.NoModel() && (x.AgentID != y.AgentID || x.Builtin != y.Builtin) {
			return false
		}
	}
	return true
}

// internalBlueprint is the definition of an internal workflow (issue
// #122): the Resolve button's resolver and the project documentation.
func internalBlueprint(key string) (seed.Blueprint, bool) {
	switch key {
	case store.GlobalResolve:
		return seed.ResolveConflictBlueprint(), true
	case store.GlobalDocs:
		return seed.DocsBlueprint(), true
	case store.GlobalBuild:
		return seed.BuildBlueprint(), true
	case store.GlobalImport:
		return seed.ImportBlueprint(), true
	case store.GlobalReconcile:
		return seed.ReconcileBlueprint(), true
	}
	return seed.Blueprint{}, false
}

// ensureInternal returns the project's internal workflow with key, synced
// to its definition (steps that run a built-in profile, never an agent). A
// missing one adopts the project's workflow of the same name (the issue
// #102 and #105 copies, whose steps used agents removed by issue #122),
// keeping its runs; otherwise it is created when create is set, and ok is
// false when it is not. n counts the rows created, adopted or changed.
func (s *Server) ensureInternal(ctx context.Context, projectID int64, key string, create bool) (wf store.Workflow, ok bool, n int, err error) {
	bp, known := internalBlueprint(key)
	if !known {
		return wf, false, 0, fmt.Errorf("unknown internal workflow %q", key)
	}
	steps, err := s.blueprintSteps(ctx, bp)
	if err != nil {
		return wf, false, 0, err
	}
	wfs, err := s.store.ListWorkflows(ctx, projectID)
	if err != nil {
		return wf, false, 0, err
	}
	wf, err = s.store.GlobalWorkflow(ctx, projectID, key)
	switch {
	case err == nil:
		n, err = s.syncGlobal(ctx, wf, wfs, bp, steps)
		if err != nil {
			return wf, true, n, err
		}
		wf, err = s.store.GetWorkflow(ctx, wf.ID)
		return wf, true, n, err
	case !errors.Is(err, store.ErrNotFound):
		return wf, false, 0, err
	}
	for _, old := range wfs {
		if old.IsGlobal() || !strings.EqualFold(old.Name, bp.Name) {
			continue
		}
		if err := s.store.SetWorkflowGlobal(ctx, old.ID, key, bp.Name, bp.Description); err != nil {
			return wf, false, 0, err
		}
		if err := s.store.ReplaceSteps(ctx, old.ID, steps); err != nil {
			return wf, false, 0, err
		}
		_ = s.store.AddProjectEvent(ctx, projectID, "info", "workflow.adopted",
			fmt.Sprintf("Workflow %q now runs Copperforge's built-in step instead of an agent and is kept out of the workflow list; its runs are kept", bp.Name))
		wf, err = s.store.GetWorkflow(ctx, old.ID)
		return wf, err == nil, 1, err
	}
	if !create {
		return wf, false, 0, nil
	}
	id, err := s.store.CreateWorkflow(ctx, store.Workflow{ProjectID: projectID, Name: bp.Name, Description: bp.Description, GlobalKey: key}, steps)
	if err != nil {
		return wf, false, 0, fmt.Errorf("create workflow %q: %w", bp.Name, err)
	}
	_ = s.store.AddProjectEvent(ctx, projectID, "info", "workflow.created", fmt.Sprintf("Internal workflow %q created", bp.Name))
	wf, err = s.store.GetWorkflow(ctx, id)
	return wf, err == nil, 1, err
}

// editableWorkflow loads the path's workflow for a change to its steps,
// variables or settings, refusing global workflows with 409.
func (s *Server) editableWorkflow(w http.ResponseWriter, r *http.Request) (store.Workflow, bool) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return wf, false
	}
	if wf.IsGlobal() {
		s.globalRefused(w, r)
		return wf, false
	}
	return wf, true
}

// globalRefused answers a change to a global workflow.
func (s *Server) globalRefused(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusConflict, "Built-in workflows are defined by Copperforge and cannot be changed or deleted. Disable it for this project, or clone a shared one to make an editable copy.")
}

// handleWorkflowToggle disables or re-enables a global workflow for its
// project (issue #122).
func (s *Server) handleWorkflowToggle(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	if !wf.IsGlobal() {
		s.errorPage(w, r, http.StatusConflict, "Only built-in workflows can be disabled; delete this workflow instead.")
		return
	}
	disable := r.PostFormValue("disabled") == "true"
	if err := s.store.SetWorkflowDisabled(r.Context(), wf.ID, disable); err != nil {
		s.storeError(w, r, err)
		return
	}
	state, msg := "enabled", "Workflow enabled for this project."
	if disable {
		state, msg = "disabled", "Workflow disabled for this project: it starts no new runs until you enable it again."
	}
	_ = s.store.AddProjectEvent(r.Context(), wf.ProjectID, "info", "workflow."+state, fmt.Sprintf("Built-in workflow %q %s", wf.Name, state))
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, fmt.Sprintf("/workflows/%d", wf.ID))
}

// disabledMessage is the user-facing text for store.ErrWorkflowDisabled.
func disabledMessage(err error) (string, bool) {
	if errors.Is(err, store.ErrWorkflowDisabled) {
		return "This workflow is disabled for the project; enable it on the workflow page first.", true
	}
	return "", false
}

// stepKindOf is a step's kind, with "" read as an agent step.
func stepKindOf(st store.Step) string {
	if st.Kind == "" {
		return store.StepAgent
	}
	return st.Kind
}
