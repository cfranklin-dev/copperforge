package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// ---- Workflow export and import (issue #95) -----------------------------
//
// The file is JSON: workflows with their steps, variables, conditions,
// approval flags and spend cap, plus the agents their steps use (model,
// effort, output limit, system prompt, base prompt modules). Agents and
// sub-workflows are referenced by name. Webhook tokens, schedules,
// notification targets, project settings, credentials and run history are
// never exported.

const (
	exportFormat    = "copperforge-workflows"
	exportVersion   = 1
	maxImportBytes  = 1 << 20
	maxImportFlows  = 50
	maxImportSteps  = 100
	maxImportAgents = 100
)

type exportFile struct {
	Format     string           `json:"format"`
	Version    int              `json:"version"`
	ExportedAt time.Time        `json:"exported_at"`
	Agents     []exportAgent    `json:"agents"`
	Workflows  []exportWorkflow `json:"workflows"`
}

type exportAgent struct {
	Name           string   `json:"name"`
	Role           string   `json:"role,omitempty"`
	Model          string   `json:"model"`
	Effort         string   `json:"effort"`
	MaxTokens      int64    `json:"max_tokens"`
	SystemPrompt   string   `json:"system_prompt"`
	SkipBasePrompt bool     `json:"skip_base_prompt,omitempty"`
	BaseModules    []string `json:"base_modules"`
}

type exportWorkflow struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	CostCapUSD  float64          `json:"cost_cap_usd,omitempty"`
	Variables   []exportVariable `json:"variables"`
	Steps       []exportStep     `json:"steps"`
}

type exportVariable struct {
	Name        string   `json:"name"`
	Default     string   `json:"default"`
	Description string   `json:"description,omitempty"`
	Choices     []string `json:"choices,omitempty"`
}

type exportStep struct {
	Name             string   `json:"name"`
	Kind             string   `json:"kind"`
	Agent            string   `json:"agent,omitempty"`
	PromptTemplate   string   `json:"prompt_template"`
	Condition        string   `json:"condition,omitempty"`
	RequiresApproval bool     `json:"requires_approval,omitempty"`
	RepoAccess       string   `json:"repo_access,omitempty"`
	Batch            bool     `json:"batch,omitempty"`
	SubWorkflows     []string `json:"sub_workflows,omitempty"`
	NodeTools        bool     `json:"node_tools,omitempty"` // dev node tools (issue #128)
	// Files from before issue #128: "sandbox" (the removed sandbox tools)
	// is ignored, since dev node tools are opt-in; test steps (kind "test",
	// command, allow_failure) are refused by the step form.
	Sandbox      bool   `json:"sandbox,omitempty"`
	Command      string `json:"command,omitempty"`
	AllowFailure bool   `json:"allow_failure,omitempty"`
}

// buildExport assembles the file for the given workflows of one project.
func (s *Server) buildExport(ctx context.Context, wfs []store.Workflow) (exportFile, error) {
	out := exportFile{Format: exportFormat, Version: exportVersion, ExportedAt: time.Now().UTC()}
	all, err := s.store.ListWorkflows(ctx, wfs[0].ProjectID)
	if err != nil {
		return out, err
	}
	names := map[int64]string{}
	for _, w := range all {
		names[w.ID] = w.Name
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return out, err
	}
	agentByID := map[int64]store.Agent{}
	for _, a := range agents {
		agentByID[a.ID] = a
	}
	usedAgents := map[int64]bool{}
	included := map[int64]bool{}
	queue := append([]store.Workflow(nil), wfs...)
	for len(queue) > 0 {
		w := queue[0]
		queue = queue[1:]
		if included[w.ID] {
			continue
		}
		included[w.ID] = true
		steps, err := s.store.ListSteps(ctx, w.ID)
		if err != nil {
			return out, err
		}
		vars, err := s.store.ListVariables(ctx, w.ID)
		if err != nil {
			return out, err
		}
		ew := exportWorkflow{Name: w.Name, Description: w.Description, CostCapUSD: w.CostCapUSD,
			Variables: []exportVariable{}, Steps: []exportStep{}}
		for _, v := range vars {
			ew.Variables = append(ew.Variables, exportVariable{Name: v.Name, Default: v.Default, Description: v.Description, Choices: v.Choices})
		}
		for _, st := range steps {
			es := exportStep{Name: st.Name, Kind: st.Kind, PromptTemplate: st.PromptTemplate, Condition: st.Condition,
				RequiresApproval: st.RequiresApproval, RepoAccess: st.RepoAccess, Batch: st.Batch,
				NodeTools: st.NodeTools}
			if !st.NoModel() {
				es.Agent = st.AgentName
				usedAgents[st.AgentID] = true
			}
			if st.IsWorkflows() {
				for _, part := range strings.Split(st.SubWorkflows, ",") {
					id, _ := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
					if name, ok := names[id]; ok {
						es.SubWorkflows = append(es.SubWorkflows, name)
						if !included[id] { // a sub-workflow travels with its parent
							if sub, err := s.store.GetWorkflow(ctx, id); err == nil {
								queue = append(queue, sub)
							}
						}
					}
				}
			}
			ew.Steps = append(ew.Steps, es)
		}
		out.Workflows = append(out.Workflows, ew)
	}
	out.Agents = []exportAgent{}
	for _, a := range agents { // in the agents list order
		if usedAgents[a.ID] {
			out.Agents = append(out.Agents, exportAgent{Name: a.Name, Role: a.Role, Model: a.Model, Effort: a.Effort, MaxTokens: a.MaxTokens,
				SystemPrompt: a.SystemPrompt, SkipBasePrompt: a.SkipBasePrompt, BaseModules: prompt.ParseModules(a.BaseModules)})
		}
	}
	return out, nil
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func (s *Server) sendExport(w http.ResponseWriter, r *http.Request, name string, wfs []store.Workflow) {
	f, err := s.buildExport(r.Context(), wfs)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	file := strings.Trim(unsafeFileChars.ReplaceAllString(name, "-"), "-")
	if file == "" {
		file = "workflows"
	}
	_ = s.store.AddProjectEvent(r.Context(), wfs[0].ProjectID, "info", "workflow.exported",
		fmt.Sprintf("Exported %d workflow(s) as %s.copperforge.json", len(f.Workflows), file))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="`+file+`.copperforge.json"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(append(b, '\n'))
}

// handleWorkflowExport downloads one workflow (and its sub-workflows).
func (s *Server) handleWorkflowExport(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	if wf.IsInternal() { // no agent to export (issue #122)
		s.errorPage(w, r, http.StatusConflict, "Internal workflows cannot be exported.")
		return
	}
	s.sendExport(w, r, wf.Name, []store.Workflow{wf})
}

// handleProjectWorkflowsExport downloads all of a project's own workflows
// (not the global ones).
func (s *Server) handleProjectWorkflowsExport(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	all, err := s.store.ListWorkflows(r.Context(), p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Global workflows (issue #122) exist in every project already; a
	// workflow that uses one as a sub-workflow still takes it along.
	var wfs []store.Workflow
	for _, wf := range all {
		if !wf.IsGlobal() {
			wfs = append(wfs, wf)
		}
	}
	if len(wfs) == 0 {
		s.setFlash(w, r, "warn", "This project has no workflows to export.")
		s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/workflows")
		return
	}
	s.sendExport(w, r, p.Name+"-workflows", wfs)
}

// importReport summarises an import for the flash message.
type importReport struct {
	Workflows []string
	Renamed   []string
	Reused    []string // existing agents used by name
	Created   []string // agents created from the file
}

// planImport validates an export file for project p. Templates, conditions,
// step types, repository access, agents and sub-workflows go through the
// same checks as the forms. Agents are matched to existing ones by name
// (case-insensitive) and created otherwise.
func (s *Server) planImport(ctx context.Context, p store.Project, data []byte) ([]store.Agent, []store.ImportedWorkflow, importReport, error) {
	var rep importReport
	var file exportFile
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&file); err != nil {
		return nil, nil, rep, fmt.Errorf("not a valid JSON export file: %v", err)
	}
	if file.Format != exportFormat || file.Version != exportVersion {
		return nil, nil, rep, fmt.Errorf("not a Copperforge workflow export (format %q version %d expected)", exportFormat, exportVersion)
	}
	switch {
	case len(file.Workflows) == 0:
		return nil, nil, rep, errors.New("the file contains no workflows")
	case len(file.Workflows) > maxImportFlows:
		return nil, nil, rep, fmt.Errorf("at most %d workflows per file", maxImportFlows)
	case len(file.Agents) > maxImportAgents:
		return nil, nil, rep, fmt.Errorf("at most %d agents per file", maxImportAgents)
	}

	// Agents: existing ones by name, the rest validated like the agent form.
	existing, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, nil, rep, err
	}
	agentRef := map[string]int64{} // lower-case name -> ID (> 0) or -(index+1) of a new agent
	for _, a := range existing {
		agentRef[strings.ToLower(a.Name)] = a.ID
	}
	var newAgents []store.Agent
	fileAgents := map[string]exportAgent{}
	for i, ea := range file.Agents {
		key := strings.ToLower(strings.TrimSpace(ea.Name))
		if _, dup := fileAgents[key]; dup {
			return nil, nil, rep, fmt.Errorf("agent %d (%s): duplicate name", i+1, ea.Name)
		}
		fileAgents[key] = ea
		if _, ok := agentRef[key]; ok {
			rep.Reused = append(rep.Reused, ea.Name)
			continue
		}
		v := url.Values{"name": {ea.Name}, "role": {ea.Role}, "model": {ea.Model}, "effort": {ea.Effort},
			"max_tokens": {strconv.FormatInt(ea.MaxTokens, 10)}, "system_prompt": {ea.SystemPrompt}, "modules_form": {"1"}}
		if ea.SkipBasePrompt {
			v.Set("skip_base_prompt", "on")
		}
		for _, m := range ea.BaseModules {
			v.Set("module_"+m, "on")
		}
		f := formData{Values: v, Errors: formErrors{}}
		a := s.agentFromForm(ctx, f, 0)
		for _, m := range ea.BaseModules {
			if !slices.ContainsFunc(prompt.Modules, func(pm prompt.Module) bool { return pm.Key == m }) {
				f.Errors["modules"] = fmt.Sprintf("unknown base prompt module %q", m)
			}
		}
		if f.Errors.any() {
			return nil, nil, rep, fmt.Errorf("agent %q: %s", ea.Name, formErrorText(f.Errors))
		}
		newAgents = append(newAgents, a)
		agentRef[key] = -int64(len(newAgents))
		rep.Created = append(rep.Created, a.Name)
	}
	// Placeholder agents let stepFromForm check agent references.
	agents := append([]store.Agent(nil), existing...)
	for i, a := range newAgents {
		a.ID = -int64(i + 1)
		agents = append(agents, a)
	}

	// Workflow names: keep them unless the project (or this file) has one.
	projectWfs, err := s.store.ListWorkflows(ctx, p.ID)
	if err != nil {
		return nil, nil, rep, err
	}
	taken := map[string]bool{}
	for _, w := range projectWfs {
		taken[strings.ToLower(w.Name)] = true
	}
	// Sub-workflow candidates: this file's workflows (placeholder IDs above
	// any real one) and the project's existing ones.
	const placeholderBase = int64(1) << 50
	fileIndex := map[string]int{}
	for i, ew := range file.Workflows {
		if _, dup := fileIndex[ew.Name]; dup {
			return nil, nil, rep, fmt.Errorf("workflow %q appears twice", ew.Name)
		}
		fileIndex[ew.Name] = i
	}
	candidates := []store.Workflow{}
	subProblems := map[int64]string{}
	for i, ew := range file.Workflows {
		id := placeholderBase + int64(i)
		candidates = append(candidates, store.Workflow{ID: id, Name: ew.Name})
		for _, st := range ew.Steps {
			switch {
			case st.RequiresApproval:
				subProblems[id] = fmt.Sprintf("its step %q requires approval", st.Name)
			case st.Kind == store.StepWorkflows:
				subProblems[id] = fmt.Sprintf("its step %q runs sub-workflows itself", st.Name)
			}
		}
	}
	for _, w := range projectWfs {
		if _, shadowed := fileIndex[w.Name]; shadowed {
			continue // a name in the file refers to the file's workflow
		}
		candidates = append(candidates, w)
		osteps, err := s.store.ListSteps(ctx, w.ID)
		if err != nil {
			return nil, nil, rep, err
		}
		for _, st := range osteps {
			switch {
			case st.RequiresApproval:
				subProblems[w.ID] = fmt.Sprintf("its step %q requires approval", st.Name)
			case st.IsWorkflows():
				subProblems[w.ID] = fmt.Sprintf("its step %q runs sub-workflows itself", st.Name)
			}
		}
	}

	var out []store.ImportedWorkflow
	for i, ew := range file.Workflows {
		where := fmt.Sprintf("workflow %q", ew.Name)
		wfForm := formData{Values: url.Values{"name": {ew.Name}, "description": {ew.Description},
			"cost_cap": {usdValue(ew.CostCapUSD)}}, Errors: formErrors{}}
		wf := store.Workflow{
			Name:        wfForm.text("name", "Name", true, 100),
			Description: wfForm.text("description", "Description", false, 2000),
			CostCapUSD:  wfForm.usd("cost_cap", "The spend cap"),
		}
		if ew.CostCapUSD < 0 {
			wfForm.Errors["cost_cap"] = "The spend cap cannot be negative."
		}
		if wfForm.Errors.any() {
			return nil, nil, rep, fmt.Errorf("%s: %s", where, formErrorText(wfForm.Errors))
		}
		if taken[strings.ToLower(wf.Name)] {
			base := wf.Name
			for n := 1; taken[strings.ToLower(wf.Name)]; n++ {
				suffix := " (imported)"
				if n > 1 {
					suffix = fmt.Sprintf(" (imported %d)", n)
				}
				wf.Name = truncateRunes(base, 100-len([]rune(suffix))) + suffix
			}
			rep.Renamed = append(rep.Renamed, base+" → "+wf.Name)
		}
		taken[strings.ToLower(wf.Name)] = true
		if len(ew.Steps) == 0 {
			return nil, nil, rep, fmt.Errorf("%s: a workflow needs at least one step", where)
		}
		if len(ew.Steps) > maxImportSteps {
			return nil, nil, rep, fmt.Errorf("%s: at most %d steps", where, maxImportSteps)
		}
		if len(ew.Variables) > store.MaxVariables {
			return nil, nil, rep, fmt.Errorf("%s: at most %d variables", where, store.MaxVariables)
		}
		iw := store.ImportedWorkflow{Workflow: wf}
		seenVar := map[string]bool{}
		for _, ev := range ew.Variables {
			f := formData{Values: url.Values{"name": {ev.Name}, "default": {ev.Default}, "description": {ev.Description},
				"choices": {strings.Join(ev.Choices, ",")}}, Errors: formErrors{}}
			v := variableFromForm(f, 0, 0)
			if seenVar[v.Name] {
				f.Errors["name"] = "duplicate variable name"
			}
			if f.Errors.any() {
				return nil, nil, rep, fmt.Errorf("%s, variable %q: %s", where, ev.Name, formErrorText(f.Errors))
			}
			seenVar[v.Name] = true
			iw.Variables = append(iw.Variables, v)
		}
		self := placeholderBase + int64(i)
		d := stepsData{Agents: agents, Vars: iw.Variables, SubProblems: subProblems}
		for _, c := range candidates {
			if c.ID != self {
				d.Workflows = append(d.Workflows, c)
			}
		}
		seenStep := map[string]bool{}
		for j, es := range ew.Steps {
			agentID := ""
			if es.Kind == "" || es.Kind == store.StepAgent {
				ref, ok := agentRef[strings.ToLower(strings.TrimSpace(es.Agent))]
				if !ok {
					return nil, nil, rep, fmt.Errorf("%s, step %q: agent %q is neither in the file nor on this instance", where, es.Name, es.Agent)
				}
				agentID = strconv.FormatInt(ref, 10)
			}
			var subIDs []string
			for _, name := range es.SubWorkflows {
				found := ""
				for _, c := range d.Workflows {
					if c.Name == name {
						found = strconv.FormatInt(c.ID, 10)
					}
				}
				if found == "" {
					return nil, nil, rep, fmt.Errorf("%s, step %q: sub-workflow %q is neither in the file nor in project %s", where, es.Name, name, p.Name)
				}
				subIDs = append(subIDs, found)
			}
			f := formData{Values: url.Values{"name": {es.Name}, "kind": {es.Kind}, "agent_id": {agentID},
				"prompt_template": {es.PromptTemplate}, "condition": {es.Condition}, "repo_access": {es.RepoAccess},
				"sub_workflows": {strings.Join(subIDs, ",")}}, Errors: formErrors{}}
			if es.NodeTools {
				f.Values.Set("node_tools", "on")
			}
			if es.RequiresApproval {
				f.Values.Set("requires_approval", "on")
			}
			if es.Batch {
				f.Values.Set("batch", "on")
			}
			st := s.stepFromForm(f, d, 0)
			if seenStep[strings.ToLower(st.Name)] {
				f.Errors["name"] = "duplicate step name"
			}
			if f.Errors.any() {
				return nil, nil, rep, fmt.Errorf("%s, step %d (%s): %s", where, j+1, es.Name, formErrorText(f.Errors))
			}
			seenStep[strings.ToLower(st.Name)] = true
			var ref int64
			if !st.NoModel() {
				ref = st.AgentID
			}
			var subs []int64
			if st.IsWorkflows() {
				for _, sid := range subIDs {
					id, _ := strconv.ParseInt(sid, 10, 64)
					if id >= placeholderBase {
						id = -(id - placeholderBase + 1)
					}
					subs = append(subs, id)
				}
			}
			st.ID, st.AgentID = 0, 0
			iw.Steps = append(iw.Steps, st)
			iw.StepAgents = append(iw.StepAgents, ref)
			iw.StepSubs = append(iw.StepSubs, subs)
			// Later steps may reference this one (stepFromForm stops at the
			// step being edited, ID 0, so earlier ones get placeholder IDs).
			st.ID = int64(j + 1)
			d.Steps = append(d.Steps, stepView{Step: st})
		}
		rep.Workflows = append(rep.Workflows, wf.Name)
		out = append(out, iw)
	}
	return newAgents, out, rep, nil
}

// handleWorkflowsImport imports an uploaded or pasted export file into a
// project, all or nothing.
func (s *Server) handleWorkflowsImport(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	back := "/projects/" + itoa64(p.ID) + "/workflows"
	fail := func(msg string) {
		s.setFlash(w, r, "error", "Nothing imported: "+msg+".")
		s.redirect(w, r, back)
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes+64<<10)
	var data []byte
	if err := r.ParseMultipartForm(maxImportBytes); err == nil {
		if file, _, err := r.FormFile("file"); err == nil {
			defer file.Close()
			data, err = io.ReadAll(io.LimitReader(file, maxImportBytes+1))
			if err != nil {
				fail("could not read the file")
				return
			}
		}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		data = []byte(r.FormValue("json"))
	}
	switch {
	case len(bytes.TrimSpace(data)) == 0:
		fail("choose an export file or paste its contents")
		return
	case len(data) > maxImportBytes:
		fail("the file is larger than 1 MiB")
		return
	}
	newAgents, wfs, rep, err := s.planImport(r.Context(), p, data)
	if err != nil {
		fail(err.Error())
		return
	}
	if _, err := s.store.ImportWorkflows(r.Context(), p.ID, newAgents, wfs); err != nil {
		if errors.Is(err, store.ErrConflict) {
			fail("a name is already taken (" + err.Error() + "); try again")
			return
		}
		s.serverError(w, r, err)
		return
	}
	msg := fmt.Sprintf("Imported %d workflow(s): %s.", len(rep.Workflows), strings.Join(rep.Workflows, ", "))
	if len(rep.Renamed) > 0 {
		msg += " Renamed: " + strings.Join(rep.Renamed, ", ") + "."
	}
	if len(rep.Reused) > 0 {
		msg += " Used existing agents: " + strings.Join(rep.Reused, ", ") + "."
	}
	if len(rep.Created) > 0 {
		msg += " Created agents: " + strings.Join(rep.Created, ", ") + "."
	}
	msg += " Webhooks are off."
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "workflow.imported", msg)
	for _, name := range rep.Created {
		_ = s.store.AddEvent(r.Context(), 0, "info", "agent.saved", fmt.Sprintf("Agent %q created by a workflow import into %s", name, p.Name))
	}
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, back)
}
