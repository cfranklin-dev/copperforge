package seed

import (
	"strings"
	"testing"

	"copperforge/internal/db"
	"copperforge/internal/profile"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// allBlueprints is every blueprint in code: offered, global, resolver and
// docs.
func allBlueprints() []Blueprint {
	out := append([]Blueprint{}, Blueprints()...)
	for _, g := range GlobalWorkflows() {
		out = append(out, g.Blueprint)
	}
	return append(out, ResolveConflictBlueprint(), DocsBlueprint())
}

// Every blueprint template must validate against the steps before it, use
// only the built-in agents (issue #122) and leave the project context to the
// system prompt (issue #54).
func TestBlueprintsValidate(t *testing.T) {
	for _, b := range allBlueprints() {
		var earlier []string
		for _, st := range b.Steps {
			if err := prompt.Validate(st.Template, earlier); err != nil && (st.Template != "" || st.Kind == "") {
				t.Errorf("%s/%s: %v", b.Key, st.Name, err)
			}
			if strings.Contains(st.Template, ".Project.Context") {
				t.Errorf("%s/%s still sends the project context", b.Key, st.Name)
			}
			if st.Kind != "" {
				if st.Agent != "" {
					t.Errorf("%s/%s: a %s step has no agent", b.Key, st.Name, st.Kind)
				}
			} else if st.Builtin != "" {
				if _, ok := profile.Lookup(st.Builtin); !ok || st.Agent != "" {
					t.Errorf("%s/%s: bad built-in profile %q", b.Key, st.Name, st.Builtin)
				}
			} else if _, ok := BuiltinAgent(st.Agent); !ok {
				t.Errorf("%s/%s: %q is not a built-in agent", b.Key, st.Name, st.Agent)
			}
			earlier = append(earlier, st.Name)
		}
	}
}

// TestBuiltinAgentDefaults checks issue #122: exactly the Coder and the
// Summarizer, with fixed prompts and sensible model defaults.
func TestBuiltinAgentDefaults(t *testing.T) {
	agents := BuiltinAgents()
	if len(agents) != 2 || agents[0].Name != "Coder" || agents[1].Name != "Summarizer" {
		t.Fatalf("agents: %+v", agents)
	}
	for _, a := range agents {
		if a.Builtin == "" || a.SystemPrompt == "" || a.Effort != "medium" || prompt.NormalizeModules(a.BaseModules) != a.BaseModules || a.BaseModules == "" {
			t.Errorf("%s: %+v", a.Name, a)
		}
	}
	if !strings.Contains(CoderAgent().SystemPrompt, "never repeat the code") {
		t.Error("the Coder repeats its code when it has write tools")
	}
}

// TestGlobalWorkflows checks the shared quick workflows (issue #122): the
// Coder codes with write access, the Summarizer's reply is the commit
// message and ticket note, and there is no approval gate.
func TestGlobalWorkflows(t *testing.T) {
	gs := GlobalWorkflows()
	if len(gs) != 2 || gs[0].Key != store.GlobalBugFix || gs[0].TicketType != "bug" || gs[1].Key != store.GlobalFeature || gs[1].TicketType != "feature" {
		t.Fatalf("globals: %+v", gs)
	}
	for _, g := range gs {
		st := g.Blueprint.Steps
		if len(st) != 5 || st[0].Agent != store.BuiltinCoder || st[0].RepoAccess != store.RepoWrite || st[1].Agent != store.BuiltinSummarizer ||
			st[2].Kind != store.StepCommit || st[3].Kind != store.StepMerge || st[4].Kind != store.StepCloseTicket {
			t.Fatalf("%s steps: %+v", g.Key, st)
		}
		for _, s := range st {
			if s.Approval {
				t.Errorf("%s/%s has an approval gate", g.Key, s.Name)
			}
		}
		if len(g.Legacy) != 3 {
			t.Errorf("%s legacy shapes: %d", g.Key, len(g.Legacy))
		}
		for _, l := range g.Legacy {
			if len(l.Steps) != 6 {
				t.Errorf("%s legacy %q: %d steps", g.Key, l.Name, len(l.Steps))
			}
		}
	}
	for _, b := range Blueprints() {
		for _, g := range gs {
			if b.Name == g.Blueprint.Name {
				t.Errorf("global workflow %q is also offered as a blueprint", b.Name)
			}
		}
	}
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	database, err := db.OpenMemory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	return store.New(database)
}

// TestInstall checks the issue #122 upgrade of an existing installation:
// the built-in agents are created, the old starters' steps move to them,
// the old agents are deleted, and a second start changes nothing. (The
// workflow sync then gives the Resolve and docs workflows their built-in
// profiles; see the web tests.)
func TestInstall(t *testing.T) {
	ctx := t.Context()
	st := openStore(t)
	ids := map[string]int64{}
	for _, name := range []string{"Planner", "Implementer", "Release Writer", "Merge Resolver", "Docs Writer", "My agent"} {
		id, err := st.CreateAgent(ctx, store.Agent{Name: name, Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 4000, SystemPrompt: "old"})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	pid, _ := st.CreateProject(ctx, store.Project{Name: "P", DefaultBranch: "main"})
	resolveID, _ := st.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: ResolveWorkflowName}, []store.Step{
		{Name: "Resolve", AgentID: ids["Merge Resolver"], PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
	})
	docsID, _ := st.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: DocsWorkflowName}, []store.Step{
		{Name: "Write docs", AgentID: ids["Docs Writer"], PromptTemplate: "old docs", RepoAccess: store.RepoWrite},
	})
	quickID, _ := st.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Mine"}, []store.Step{
		{Name: "Plan", AgentID: ids["Planner"], PromptTemplate: "p"},
		{Name: "Code", AgentID: ids["My agent"], PromptTemplate: "c"},
		{Name: "Summarize", AgentID: ids["Release Writer"], PromptTemplate: "s"},
	})

	n, err := Install(ctx, st)
	if err != nil || n != 6 {
		t.Fatalf("install removed %d, %v", n, err)
	}
	agents, _ := st.ListAgents(ctx)
	if len(agents) != 2 {
		t.Fatalf("agents: %+v", agents)
	}
	coder, _ := st.BuiltinAgent(ctx, store.BuiltinCoder)
	sum, _ := st.BuiltinAgent(ctx, store.BuiltinSummarizer)
	if coder.SystemPrompt != coderPrompt || sum.SystemPrompt != summarizerPrompt {
		t.Fatal("built-in prompts not applied")
	}
	steps, _ := st.ListSteps(ctx, resolveID)
	if steps[0].AgentID != coder.ID || steps[0].PromptTemplate != "{{.Input}}" {
		t.Errorf("resolve step: %+v", steps[0])
	}
	steps, _ = st.ListSteps(ctx, docsID)
	if steps[0].AgentID != coder.ID || steps[0].PromptTemplate != "old docs" {
		t.Errorf("docs step: %+v", steps[0])
	}
	steps, _ = st.ListSteps(ctx, quickID)
	if steps[0].AgentID != coder.ID || steps[1].AgentID != coder.ID || steps[2].AgentID != sum.ID || steps[2].PromptTemplate != "s" {
		t.Errorf("custom workflow steps: %+v", steps)
	}

	// Later starts keep custom agents and the administrator's model choice.
	if _, err := st.CreateAgent(ctx, store.Agent{Name: "Later", Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 4000}); err != nil {
		t.Fatal(err)
	}
	coder.Model = "claude-sonnet-5-5"
	if err := st.UpdateAgent(ctx, coder); err != nil {
		t.Fatal(err)
	}
	if n, err := Install(ctx, st); err != nil || n != 0 {
		t.Fatalf("second install removed %d, %v", n, err)
	}
	if agents, _ := st.ListAgents(ctx); len(agents) != 3 {
		t.Fatalf("agents after restart: %+v", agents)
	}
	if c, _ := st.BuiltinAgent(ctx, store.BuiltinCoder); c.Model != "claude-sonnet-5-5" {
		t.Fatalf("model choice lost: %s", c.Model)
	}
}

// TestHelloWorldProject checks the Hello World test project (issue #70): its
// templates validate, it is created once with its workflow on the Coder, and
// it is not recreated after being deleted.
func TestHelloWorldProject(t *testing.T) {
	wf, steps := HelloWorldWorkflow()
	var earlier []string
	for _, st := range steps {
		if err := prompt.Validate(st.PromptTemplate, earlier); err != nil {
			t.Errorf("%s: %v", st.Name, err)
		}
		earlier = append(earlier, st.Name)
	}
	ctx := t.Context()
	st := openStore(t)
	if _, err := Install(ctx, st); err != nil {
		t.Fatal(err)
	}
	ok, err := st.SeedProjectOnce(ctx, HelloWorldFlag, HelloWorldProject(), wf, steps)
	if err != nil || !ok {
		t.Fatalf("seed: %v %v", ok, err)
	}
	projects, _ := st.ListProjects(ctx)
	if len(projects) != 1 || projects[0].Name != "Hello World" || projects[0].RepoURL != "" || projects[0].WorkflowCount != 1 {
		t.Fatalf("projects %+v", projects)
	}
	wfs, _ := st.ListWorkflows(ctx, projects[0].ID)
	got, _ := st.ListSteps(ctx, wfs[0].ID)
	if len(got) != 2 || got[0].AgentName != "Coder" || got[0].RepoAccess != store.RepoWrite || got[1].Kind != store.StepCommit {
		t.Fatalf("steps %+v", got)
	}
	if _, err := st.CreateRun(ctx, wfs[0].ID, "manual", ""); err != nil {
		t.Fatalf("run the seeded workflow: %v", err)
	}
	_ = st.DeleteProject(ctx, projects[0].ID)
	if ok, err := st.SeedProjectOnce(ctx, HelloWorldFlag, HelloWorldProject(), wf, steps); ok || err != nil {
		t.Fatalf("seeded again: %v %v", ok, err)
	}
}

// TestDocsBlueprint checks issues #105 and #122: the docs workflow runs the
// built-in docs profile (no agent), has no approval gate, publishes itself (issue #180), and
// the profile names every documentation file; the resolver runs the
// resolver profile.
func TestDocsBlueprint(t *testing.T) {
	bp := DocsBlueprint()
	for _, st := range bp.Steps {
		if st.Approval {
			t.Errorf("%s: docs runs must not wait for approval", st.Name)
		}
	}
	if bp.Steps[0].Builtin != profile.Docs || bp.Steps[0].Agent != "" || bp.Steps[0].RepoAccess != store.RepoWrite || bp.Steps[1].Kind != store.StepCommit || bp.Steps[2].Kind != store.StepMerge {
		t.Fatalf("steps: %+v", bp.Steps)
	}
	p, _ := profile.Lookup(profile.Docs)
	for _, d := range DocPages() {
		if !strings.HasPrefix(d.Path, DocsDir+"/") || !strings.Contains(p.SystemPrompt, d.Path) {
			t.Errorf("docs profile does not name %s", d.Path)
		}
	}
	r := ResolveConflictBlueprint()
	rp, _ := profile.Lookup(profile.Resolve)
	if r.Steps[0].Builtin != profile.Resolve || r.Steps[0].Agent != "" || !strings.Contains(rp.SystemPrompt, "conflict markers") {
		t.Fatalf("resolver: %+v", r.Steps[0])
	}
}
