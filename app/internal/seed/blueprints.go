package seed

import (
	"fmt"

	"copperforge/internal/store"
)

// BlueprintStep is a step in a workflow template. Agent is the built-in
// agent (store.BuiltinCoder, store.BuiltinSummarizer) an agent step uses;
// blueprints never refer to other agents, so they always resolve (issue
// #122). Builtin instead names a profile (package profile) the step runs
// with no agent at all. Kind is "" for an agent step or a step kind that
// calls no model (store.StepCommit, ...), which has no agent. RepoAccess
// gives an agent step repository tools.
type BlueprintStep struct {
	Name, Agent, Builtin, Template string
	Approval                       bool
	Kind                           string
	RepoAccess                     string
	// NodeTools gives the step dev node tools (issue #128), and so test
	// containers where the project allows them (issue #165).
	NodeTools bool
}

// Blueprint is a ready-made workflow shape offered when creating a workflow.
type Blueprint struct {
	Key, Name, Description string
	Steps                  []BlueprintStep
}

// The templates leave out {{.Project.Context}}: the engine adds the project
// context to every step's system prompt, where it is cached with the rest of
// the prompt instead of being resent in each step's user turn (issue #54).

const codeTemplate = `Make this change to "{{.Project.Name}}"{{with .Project.RepoURL}} ({{.}}, branch {{$.Project.DefaultBranch}}){{end}}.
Request:
{{.Input}}`

const codeSummaryTemplate = `Summarise the change below as a git commit message: a Conventional Commits subject line of at most 72 characters, a blank line, then two to five short bullet points on what changed and why.

Request:
{{.Input}}

Change:
{{step "Code"}}`

const codeCommitTemplate = `{{step "Summarize"}}`

// The quick bug fix and quick feature workflows (issues #74, #122) take a
// ticket from request to merged change with no approval gate: the Coder
// makes the change in the repository, the Summarizer writes the summary,
// then it is committed, merged and the ticket closed. The summary is written
// once and reused as the commit message and the ticket note, which reaches
// the portal user who filed the ticket.

const quickCodeTemplate = `You are working on the project "{{.Project.Name}}"{{with .Project.RepoURL}} ({{.}}, branch {{$.Project.DefaultBranch}}){{end}}.
Request:
{{.Input}}

Find the relevant code with the repository tools, then make the smallest change that %s. Write every change with the repository tools.`

const quickSummaryTemplate = `Summarise the change below. Your reply is used as is as the git commit message and as the note sent to the person who filed the request, so write only the summary:
- first line: a commit subject in Conventional Commits form (%s: ...), at most 72 characters;
- a blank line;
- two to five short bullet points on what changed and why, in plain language.
Do not mention runs, branches, workflows or step names.

Request:
{{.Input}}

Change:
{{step "Code"}}`

func quickSteps(goal, commitType string) []BlueprintStep {
	return []BlueprintStep{
		// Dev node tools (issue #165): checks on the dev node and, where
		// the project allows them, commands in a test container.
		{Name: "Code", Agent: store.BuiltinCoder, Template: fmt.Sprintf(quickCodeTemplate, goal), RepoAccess: "write", NodeTools: true},
		{Name: "Summarize", Agent: store.BuiltinSummarizer, Template: fmt.Sprintf(quickSummaryTemplate, commitType)},
		{Name: "Commit", Kind: "commit", Template: `{{step "Summarize"}}`},
		{Name: "Merge", Kind: "merge", Template: `{{step "Summarize"}}`},
		{Name: "Close ticket", Kind: "close_ticket", Template: `{{step "Summarize"}}`},
	}
}

// QuickBugfix is the shared Quick bug fix workflow (issue #122).
func QuickBugfix() Blueprint {
	return Blueprint{
		Key: "quick-bugfix", Name: "Quick bug fix",
		Description: "Built-in, shared by every project: the Coder fixes the bug, the Summarizer writes the summary, then it is committed, merged into the default branch and the ticket closed, with no approval gate. The summary is the commit message and the ticket note. Bug tickets start it by default.",
		Steps:       quickSteps("fixes the bug", "fix"),
	}
}

// QuickFeature is the shared Quick feature workflow (issue #122).
func QuickFeature() Blueprint {
	return Blueprint{
		Key: "quick-feature", Name: "Quick feature",
		Description: "Built-in, shared by every project: the Coder adds the feature, the Summarizer writes the summary, then it is committed, merged into the default branch and the ticket closed, with no approval gate. The summary is the commit message and the ticket note. Feature tickets start it by default.",
		Steps:       quickSteps("adds the feature", "feat"),
	}
}

// Blueprints returns the workflow templates offered when creating a
// workflow. The quick workflows are not among them: every project already
// has them (GlobalWorkflows); clone one for an editable copy.
func Blueprints() []Blueprint {
	return []Blueprint{
		{Key: "blank", Name: "Blank", Description: "Start with no steps."},
		{
			Key: "code-commit", Name: "Code → Summarize → Commit",
			Description: "The Coder makes the change in the repository, the Summarizer writes the commit message, and a commit step saves it to the run branch for you to review and merge.",
			Steps: []BlueprintStep{
				{Name: "Code", Agent: store.BuiltinCoder, Template: codeTemplate, RepoAccess: "write"},
				{Name: "Summarize", Agent: store.BuiltinSummarizer, Template: codeSummaryTemplate},
				{Name: "Commit", Kind: "commit", Template: codeCommitTemplate},
			},
		},
	}
}

// FindBlueprint returns the offered blueprint with key, or false.
func FindBlueprint(key string) (Blueprint, bool) {
	for _, b := range Blueprints() {
		if b.Key == key {
			return b, true
		}
	}
	return Blueprint{}, false
}
