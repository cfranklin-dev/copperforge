package web

import (
	"testing"

	"copperforge/internal/store"
)

// The workflow shapes many web tests run on. They were blueprints before
// issue #122 removed the agents they used; the tests only need a realistic
// multi-step workflow, so setupWorkflow builds them directly with ordinary
// agents of the old names.

const legacyPlanTemplate = `You are working on the project "{{.Project.Name}}"{{with .Project.RepoURL}} ({{.}}, branch {{$.Project.DefaultBranch}}){{end}}.
Request:
{{.Input}}

Write an implementation plan for this request.`

const legacyImplementTemplate = `Implement the following plan for "{{.Project.Name}}".
Original request:
{{.Input}}

Plan:
{{step "Plan"}}`

const legacyReviewTemplate = `Review the implementation below against the request and the plan.

Request:
{{.Input}}

Plan:
{{step "Plan"}}

Implementation:
{{step "Implement"}}`

const legacyTestTemplate = `Design tests for this change to "{{.Project.Name}}".

Request:
{{.Input}}

Implementation:
{{step "Implement"}}`

const legacyReleaseTemplate = `Write release notes for this change.

Request:
{{.Input}}

Implementation:
{{step "Implement"}}

Review outcome:
{{step "Review"}}`

const legacyDesignTemplate = `Design the user interface for this request to "{{.Project.Name}}".
Request and requirements:
{{.Input}}`

const legacyDesignedImplementTemplate = `Implement the following request for "{{.Project.Name}}", following the approved design.
Request:
{{.Input}}

Approved design (rationale and HTML prototype; match its layout, styling and states):
{{step "Design"}}`

const legacyDesignedReviewTemplate = `Review the implementation below against the request and the approved design.

Request:
{{.Input}}

Approved design:
{{step "Design"}}

Implementation:
{{step "Implement"}}`

const legacyPrototypeDesignTemplate = `Design the main screens of a first prototype of this app for "{{.Project.Name}}". Cover only what a person needs to judge the idea: the core flow, not settings, accounts or edge features.
Request:
{{.Input}}`

const legacyPrototypeBuildTemplate = `Build a working prototype of this app for "{{.Project.Name}}" in the repository, following the approved design.
Request:
{{.Input}}

Approved design (rationale and HTML prototype; match its layout, styling and states):
{{step "Design"}}

Keep it as small as possible while it really works: only the core flow from the design, the default stack, the fewest files and no optional features. Write every file with the repository tools, including a readme with how to run it. End with a short list of the files and how to try the prototype.`

const legacyPrototypeCommitTemplate = `Add the app prototype from run {{.Run.ID}}`

type legacyStep struct {
	Name, Agent, Template string
	Approval              bool
	Kind                  string
	RepoAccess            string
}

var legacyBlueprints = map[string][]legacyStep{
	"blank": {}, // no steps; setupWorkflow still creates an agent for tests to add steps with
	"design-first": {
		{Name: "Design", Agent: "Designer", Template: legacyDesignTemplate},
		{Name: "Implement", Agent: "Implementer", Template: legacyDesignedImplementTemplate, Approval: true},
		{Name: "Review", Agent: "Reviewer", Template: legacyDesignedReviewTemplate},
	},
	"prototype": {
		{Name: "Design", Agent: "Designer", Template: legacyPrototypeDesignTemplate},
		{Name: "Build", Agent: "Implementer", Template: legacyPrototypeBuildTemplate, Approval: true, RepoAccess: "write"},
		{Name: "Commit", Kind: "commit", Template: legacyPrototypeCommitTemplate},
	},
	"plan-implement-review": {
		{Name: "Plan", Agent: "Planner", Template: legacyPlanTemplate},
		{Name: "Implement", Agent: "Implementer", Template: legacyImplementTemplate},
		{Name: "Review", Agent: "Reviewer", Template: legacyReviewTemplate},
	},
	"full-delivery": {
		{Name: "Plan", Agent: "Planner", Template: legacyPlanTemplate},
		{Name: "Implement", Agent: "Implementer", Template: legacyImplementTemplate, Approval: true},
		{Name: "Test", Agent: "Test Engineer", Template: legacyTestTemplate},
		{Name: "Review", Agent: "Reviewer", Template: legacyReviewTemplate},
		{Name: "Release notes", Agent: "Release Writer", Template: legacyReleaseTemplate, Approval: true},
	},
}

// legacyAgentModels are the models the old starter agents used.
var legacyAgentModels = map[string]string{"Planner": "claude-opus-5-5", "Implementer": "claude-opus-5-5", "Reviewer": "claude-sonnet-5-5",
	"Test Engineer": "claude-sonnet-5-5", "Release Writer": "claude-haiku-5-5", "Designer": "claude-opus-5-5"}

// legacySteps creates the agents a legacy shape needs (once) and returns its
// steps.
func legacySteps(t *testing.T, e *testEnv, key string) []store.Step {
	t.Helper()
	shape, ok := legacyBlueprints[key]
	if !ok {
		t.Fatalf("unknown workflow shape %q", key)
	}
	ctx := t.Context()
	agents, err := e.store.ListAgents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]int64{}
	for _, a := range agents {
		ids[a.Name] = a.ID
	}
	if len(shape) == 0 {
		if len(agents) == 0 {
			if _, err := e.store.CreateAgent(ctx, store.Agent{Name: "Implementer", Model: legacyAgentModels["Implementer"], Effort: "medium", MaxTokens: 32000}); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	var steps []store.Step
	for _, ls := range shape {
		st := store.Step{Name: ls.Name, Kind: ls.Kind, PromptTemplate: ls.Template, RequiresApproval: ls.Approval, RepoAccess: ls.RepoAccess}
		if ls.Kind == "" {
			id, ok := ids[ls.Agent]
			if !ok {
				id, err = e.store.CreateAgent(ctx, store.Agent{Name: ls.Agent, Model: legacyAgentModels[ls.Agent], Effort: "medium", MaxTokens: 32000,
					SystemPrompt: "You are the " + ls.Agent + "."})
				if err != nil {
					t.Fatal(err)
				}
				ids[ls.Agent] = id
			}
			st.AgentID = id
		}
		steps = append(steps, st)
	}
	return steps
}
