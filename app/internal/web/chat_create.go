package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// Chat tools that set up projects and workflows (issue #22). They go through
// the same validation as the web forms (parseProject, variableFromForm,
// stepFromForm), never accept git credentials, and log every creation.

// Chat setup tool names.
const (
	toolListAgents     = "list_agents"
	toolCreateProject  = "create_project"
	toolCreateWorkflow = "create_workflow"
)

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

// setupTools returns the definitions of the project and workflow tools.
func setupTools() []llm.Tool {
	return []llm.Tool{
		{Name: toolListAgents, Description: "List the Copperforge agents (name, role, model, effort) that workflow steps can use.",
			Properties: map[string]any{}},
		{Name: toolCreateProject, Description: "Create a new Copperforge project. Only call this after the person has agreed to the name, description and context. " +
			"This conversation is then attached to the new project. Git credentials cannot be set here; the person adds them on the project page.",
			Properties: map[string]any{
				"name":           strProp("Project name (unique, at most 100 characters)."),
				"description":    strProp("One or two sentences describing the project."),
				"context":        strProp("Long-form context notes added to every model call for the project: architecture, conventions, stack, constraints."),
				"repo_url":       strProp("Optional repository URL (https://, ssh:// or git@host:path), without credentials."),
				"default_branch": strProp("Default branch of the repository; defaults to main."),
			}, Required: []string{"name"}},
		{Name: toolCreateWorkflow, Description: "Create a workflow in a project, with its variables and steps. Only call this after the person has agreed to the design. " +
			"Steps run in order. Agent steps send a Go-template prompt to an agent ({{.Input}}, {{.Vars.name}}, {{.Previous}}, {{step \"Earlier step\"}}, {{.Project.Name}}); " +
			"commit steps commit the run's pending repository changes to the run branch and use prompt_template as the commit message; " +
			"merge steps merge the run branch into the project's default branch inside Copperforge (never pushed; conflicts fail the step) and use prompt_template as the merge commit message; " +
			"close_ticket steps resolve the ticket that started the run (ticket-triggered runs) with prompt_template as the closing note, referencing the merge commit ({{.Run.MergeCommit}}); the submitter then confirms the fix.",
			Properties: map[string]any{
				"project":     strProp("Name of an existing project. Defaults to the project this conversation is about."),
				"name":        strProp("Workflow name, unique within the project."),
				"description": strProp("What the workflow is for."),
				"variables": map[string]any{"type": "array", "description": "Workflow variables set per run.", "items": map[string]any{
					"type": "object", "required": []string{"name"},
					"properties": map[string]any{
						"name":        strProp("Variable name: letters, digits and underscores."),
						"default":     strProp("Default value."),
						"description": strProp("What the variable controls."),
						"choices":     map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Allowed values; empty for free text."},
					}}},
				"steps": map[string]any{"type": "array", "description": "Steps in run order.", "items": map[string]any{
					"type": "object", "required": []string{"name"},
					"properties": map[string]any{
						"name":              strProp("Step name; no quotes or braces."),
						"type":              map[string]any{"type": "string", "enum": []string{"agent", "commit", "merge", "close_ticket"}, "description": "agent (default), commit (commits the run's staged repository changes to its branch), merge (merges the run's branch into the project's default branch inside Copperforge; never pushes), close_ticket (closes the ticket that started the run, with prompt_template as the closing note; the merge commit is referenced automatically)."},
						"agent":             strProp("Agent name for agent steps (see list_agents)."),
						"prompt_template":   strProp("Prompt template (agent steps), commit message template (commit and merge steps) or closing note (close_ticket steps)."),
						"condition":         strProp("Optional condition expression without {{ }}, e.g. eq .Vars.mode \"full\"."),
						"requires_approval": map[string]any{"type": "boolean", "description": "Pause the run for human approval before this step."},
						"repo_access":       map[string]any{"type": "string", "enum": []string{"", "read", "write"}, "description": "Repository tools for agent steps; on GitHub, Gitea or Forgejo remotes they include read-only issue and pull request tools."},
						"node_tools":        map[string]any{"type": "boolean", "description": "Agent steps with repository access: also offer the dev node tools (read-only checks on the project's dev node, such as the app's container logs, and a security-reviewed redeploy of the dev branch there). The project needs a dev node."},
					}}},
			}, Required: []string{"name", "steps"}},
	}
}

// setupToolsPrompt explains the setup tools in the chat's system prompt.
const setupToolsPrompt = "\n\n<setup_tools>\nYou can set up Copperforge for the person: list_agents shows the agents steps can use, " +
	"create_project creates a project (and attaches this conversation to it), and create_workflow creates a workflow with its variables and steps. " +
	"Before calling a create tool, show the person what you will create and wait for their explicit go-ahead in a later message. " +
	"After creating something, tell them where to find it (the tool result gives the page path). Never ask for or include passwords, tokens or keys.\n</setup_tools>"

// chatSetup runs the setup tools for one chat.
type chatSetup struct {
	s      *Server
	chatID int64
}

// isSetupTool reports whether name is one of the setup tools.
func isSetupTool(name string) bool {
	return name == toolListAgents || name == toolCreateProject || name == toolCreateWorkflow
}

func (cs chatSetup) run(ctx context.Context, call llm.ToolCall) llm.ToolResult {
	switch call.Name {
	case toolListAgents:
		return cs.listAgents(ctx)
	case toolCreateProject:
		return cs.createProject(ctx, call.Input)
	case toolCreateWorkflow:
		return cs.createWorkflow(ctx, call.Input)
	}
	return llm.ToolResult{Content: "error: unknown tool", IsError: true}
}

func setupFail(what, msg string) llm.ToolResult {
	return llm.ToolResult{Content: "error: " + msg, IsError: true, Summary: what + " failed: " + msg}
}

// formErrorText joins form errors into one message, in a stable order.
func formErrorText(e formErrors) string {
	keys := make([]string, 0, len(e))
	for k := range e {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+e[k])
	}
	return strings.Join(parts, "; ")
}

func (cs chatSetup) listAgents(ctx context.Context) llm.ToolResult {
	agents, err := cs.s.store.ListAgents(ctx)
	if err != nil {
		return setupFail("list agents", "could not load the agents")
	}
	if len(agents) == 0 {
		return llm.ToolResult{Content: "There are no agents yet; the person must create one on the Agents page before adding agent steps.", Summary: "listed agents (none)"}
	}
	var b strings.Builder
	for _, a := range agents {
		fmt.Fprintf(&b, "- %s", a.Name)
		if a.Role != "" {
			fmt.Fprintf(&b, " (%s)", a.Role)
		}
		fmt.Fprintf(&b, ": %s, effort %s\n", a.Model, a.Effort)
	}
	return llm.ToolResult{Content: b.String(), Summary: fmt.Sprintf("listed agents (%d)", len(agents))}
}

func (cs chatSetup) createProject(ctx context.Context, input json.RawMessage) llm.ToolResult {
	var in struct {
		Name          string `json:"name"`
		Description   string `json:"description"`
		Context       string `json:"context"`
		RepoURL       string `json:"repo_url"`
		DefaultBranch string `json:"default_branch"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return setupFail("create project", "invalid input: "+err.Error())
	}
	if strings.TrimSpace(in.DefaultBranch) == "" {
		in.DefaultBranch = "main"
	}
	// Only these fields: credentials and the push setting are never taken
	// from a model.
	f := formData{Values: url.Values{"name": {in.Name}, "description": {in.Description}, "context": {in.Context},
		"repo_url": {in.RepoURL}, "default_branch": {in.DefaultBranch}}, Errors: formErrors{}}
	p, _ := parseProject(f)
	if f.Errors.any() {
		return setupFail("create project", formErrorText(f.Errors))
	}
	id, err := cs.s.store.CreateProject(ctx, p)
	if errors.Is(err, store.ErrConflict) {
		return setupFail("create project", "a project named "+strconv.Quote(p.Name)+" already exists")
	}
	if err != nil {
		return setupFail("create project", "could not save the project")
	}
	if err := cs.s.saveProjectCredentials(ctx, id, p, "", false); err != nil { // deploy key for SSH remotes
		cs.s.log.Warn("deploy key for chat-created project", "project", id, "err", err)
	}
	if c, err := cs.s.store.GetChat(ctx, cs.chatID); err == nil {
		_ = cs.s.store.UpdateChatAs(ctx, cs.chatID, id, store.ChatSpeaker{Model: c.Model, AgentID: c.AgentID})
	}
	_ = cs.s.store.AddProjectEvent(ctx, id, "info", "project.saved", fmt.Sprintf("Project %q created from chat #%d", p.Name, cs.chatID))
	cs.s.seedProjectWorkflows(ctx, id)
	page := "/projects/" + strconv.FormatInt(id, 10)
	return llm.ToolResult{
		Content: fmt.Sprintf("Created project %q (page %s). This conversation is now about it. Pushing is off and no credentials are set; "+
			"the person can change that on the project page.", p.Name, page),
		Summary: fmt.Sprintf("created project %q (%s)", p.Name, page),
	}
}

func (cs chatSetup) createWorkflow(ctx context.Context, input json.RawMessage) llm.ToolResult {
	var in struct {
		Project     string `json:"project"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Variables   []struct {
			Name        string   `json:"name"`
			Default     string   `json:"default"`
			Description string   `json:"description"`
			Choices     []string `json:"choices"`
		} `json:"variables"`
		Steps []struct {
			Name             string `json:"name"`
			Type             string `json:"type"`
			Agent            string `json:"agent"`
			PromptTemplate   string `json:"prompt_template"`
			Condition        string `json:"condition"`
			RequiresApproval bool   `json:"requires_approval"`
			RepoAccess       string `json:"repo_access"`
			NodeTools        bool   `json:"node_tools"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return setupFail("create workflow", "invalid input: "+err.Error())
	}
	project, err := cs.findProject(ctx, in.Project)
	if err != nil {
		return setupFail("create workflow", err.Error())
	}
	wf := store.Workflow{ProjectID: project.ID}
	wfForm := formData{Values: url.Values{"name": {in.Name}, "description": {in.Description}}, Errors: formErrors{}}
	wf.Name = wfForm.text("name", "Name", true, 100)
	wf.Description = wfForm.text("description", "Description", false, 2000)
	if wfForm.Errors.any() {
		return setupFail("create workflow", formErrorText(wfForm.Errors))
	}
	if len(in.Steps) == 0 {
		return setupFail("create workflow", "a workflow needs at least one step")
	}
	if len(in.Variables) > store.MaxVariables {
		return setupFail("create workflow", fmt.Sprintf("at most %d variables", store.MaxVariables))
	}

	var vars []store.Variable
	seenVar := map[string]bool{}
	for i, v := range in.Variables {
		f := formData{Values: url.Values{"name": {v.Name}, "default": {v.Default}, "description": {v.Description},
			"choices": {strings.Join(v.Choices, ",")}}, Errors: formErrors{}}
		sv := variableFromForm(f, 0, 0)
		if seenVar[sv.Name] {
			f.Errors["name"] = "duplicate variable name"
		}
		if f.Errors.any() {
			return setupFail("create workflow", fmt.Sprintf("variable %d (%s): %s", i+1, v.Name, formErrorText(f.Errors)))
		}
		seenVar[sv.Name] = true
		vars = append(vars, sv)
	}

	agents, err := cs.s.store.ListAgents(ctx)
	if err != nil {
		return setupFail("create workflow", "could not load the agents")
	}
	byName := map[string]int64{}
	for _, a := range agents {
		byName[strings.ToLower(a.Name)] = a.ID
	}
	d := stepsData{Agents: agents, Vars: vars}
	var steps []store.Step
	seenStep := map[string]bool{}
	for i, sp := range in.Steps {
		agentID := ""
		if id, ok := byName[strings.ToLower(strings.TrimSpace(sp.Agent))]; ok {
			agentID = strconv.FormatInt(id, 10)
		}
		f := formData{Values: url.Values{"name": {sp.Name}, "kind": {sp.Type}, "agent_id": {agentID},
			"prompt_template": {sp.PromptTemplate}, "condition": {sp.Condition}, "repo_access": {sp.RepoAccess}}, Errors: formErrors{}}
		if sp.RequiresApproval {
			f.Values.Set("requires_approval", "on")
		}
		if sp.NodeTools {
			f.Values.Set("node_tools", "on")
		}
		st := cs.s.stepFromForm(f, d, 0)
		if _, bad := f.Errors["agent_id"]; bad {
			f.Errors["agent_id"] = fmt.Sprintf("no agent named %q (use list_agents)", sp.Agent)
		}
		if seenStep[strings.ToLower(st.Name)] {
			f.Errors["name"] = "duplicate step name"
		}
		if f.Errors.any() {
			return setupFail("create workflow", fmt.Sprintf("step %d (%s): %s", i+1, sp.Name, formErrorText(f.Errors)))
		}
		seenStep[strings.ToLower(st.Name)] = true
		steps = append(steps, st)
		// Later steps may reference this one; stepFromForm stops at the
		// step being edited (ID 0), so earlier steps get placeholder IDs.
		st.ID = int64(i + 1)
		d.Steps = append(d.Steps, stepView{Step: st})
	}

	id, err := cs.s.store.CreateWorkflow(ctx, wf, steps)
	if errors.Is(err, store.ErrConflict) {
		return setupFail("create workflow", fmt.Sprintf("project %q already has a workflow named %q", project.Name, wf.Name))
	}
	if err != nil {
		return setupFail("create workflow", "could not save the workflow")
	}
	for _, v := range vars {
		v.WorkflowID = id
		if _, err := cs.s.store.CreateVariable(ctx, v); err != nil {
			_ = cs.s.store.DeleteWorkflow(context.WithoutCancel(ctx), id) // all or nothing
			return setupFail("create workflow", "variable "+v.Name+": "+err.Error())
		}
	}
	_ = cs.s.store.AddProjectEvent(ctx, project.ID, "info", "workflow.saved",
		fmt.Sprintf("Workflow %q of project %q created from chat #%d", wf.Name, project.Name, cs.chatID))
	page := "/workflows/" + strconv.FormatInt(id, 10)
	return llm.ToolResult{
		Content: fmt.Sprintf("Created workflow %q in project %q with %d step(s) and %d variable(s) (page %s). Webhooks are off; the person starts runs from the workflow page.",
			wf.Name, project.Name, len(steps), len(vars), page),
		Summary: fmt.Sprintf("created workflow %q in %q (%s)", wf.Name, project.Name, page),
	}
}

// findProject resolves a project by name, defaulting to the chat's project.
func (cs chatSetup) findProject(ctx context.Context, name string) (store.Project, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		c, err := cs.s.store.GetChat(ctx, cs.chatID)
		if err != nil || c.ProjectID == 0 {
			return store.Project{}, errors.New("no project given and this conversation is not about a project; pass project or create one first")
		}
		return cs.s.store.GetProject(ctx, c.ProjectID)
	}
	projects, err := cs.s.store.ListProjects(ctx)
	if err != nil {
		return store.Project{}, errors.New("could not load the projects")
	}
	for _, p := range projects {
		if strings.EqualFold(p.Name, name) {
			return p, nil
		}
	}
	return store.Project{}, fmt.Errorf("no project named %q", name)
}
