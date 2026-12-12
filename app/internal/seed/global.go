package seed

import (
	"fmt"

	"copperforge/internal/store"
)

// GlobalWorkflow is one of the shared workflows (issue #122): defined here
// once and synced into every project, where it cannot be edited or deleted,
// only disabled for that project. Clone it for a project-specific variant.
type GlobalWorkflow struct {
	Key        string // store.GlobalBugFix, ...
	TicketType string // the ticket type that starts it by default
	Blueprint  Blueprint
	// Legacy are the earlier versions of this workflow that projects may
	// hold as ordinary workflows: the issue #74 copy every new project got,
	// and the issue #117/#118 version (named "Bug fix" / "Add feature" once
	// #118 adopted it) that the revert of those issues left behind. A
	// project's unedited copy under one of these names (same step names,
	// kinds and templates; agents are ignored, since the agent rework moved
	// them) becomes the project's global workflow, keeping its runs and
	// triggers.
	Legacy []Blueprint
}

// GlobalWorkflows returns the global workflows in display order.
func GlobalWorkflows() []GlobalWorkflow {
	return []GlobalWorkflow{
		{Key: store.GlobalBugFix, TicketType: "bug", Blueprint: QuickBugfix(), Legacy: []Blueprint{
			legacyQuick("Quick bug fix", "fixes the bug", "fix"),
			reviewedQuick("Quick bug fix", "fixes the bug", "fix"),
			reviewedQuick("Bug fix", "fixes the bug", "fix"),
		}},
		{Key: store.GlobalFeature, TicketType: "feature", Blueprint: QuickFeature(), Legacy: []Blueprint{
			legacyQuick("Quick feature", "adds the feature", "feat"),
			reviewedQuick("Quick feature", "adds the feature", "feat"),
			reviewedQuick("Add feature", "adds the feature", "feat"),
		}},
	}
}

// The issue #74 quick workflow templates, kept to recognise unedited copies.

const legacyPlanTemplate = `You are working on the project "{{.Project.Name}}"{{with .Project.RepoURL}} ({{.}}, branch {{$.Project.DefaultBranch}}){{end}}.
Request:
{{.Input}}

Look at the relevant code with the repository tools, then write a short, concrete plan for the smallest change that %s. Name the files to change.`

const legacyImplementTemplate = `Implement the following plan for "{{.Project.Name}}" in the repository. Write every change with the repository tools and keep it as small as the plan allows.
Original request:
{{.Input}}

Plan:
{{step "Plan"}}

End with a short list of the files you changed.`

const legacySummaryTemplate = `Summarise the change below. Your reply is used as is as the git commit message and as the note sent to the person who filed the request, so write only the summary:
- first line: a commit subject in Conventional Commits form (%s: ...), at most 72 characters;
- a blank line;
- two to five short bullet points on what changed and why, in plain language.
Do not mention runs, branches, workflows or step names.

Request:
{{.Input}}

Plan:
{{step "Plan"}}

Implementation:
{{step "Implement"}}`

func legacyQuick(name, goal, commitType string) Blueprint {
	return Blueprint{Name: name, Steps: []BlueprintStep{
		{Name: "Plan", Template: fmt.Sprintf(legacyPlanTemplate, goal), RepoAccess: "read"},
		{Name: "Implement", Template: legacyImplementTemplate, RepoAccess: "write"},
		{Name: "Summarize", Template: fmt.Sprintf(legacySummaryTemplate, commitType)},
		{Name: "Commit", Kind: "commit", Template: `{{step "Summarize"}}`},
		{Name: "Merge", Kind: "merge", Template: `{{step "Summarize"}}`},
		{Name: "Close ticket", Kind: "close_ticket", Template: `{{step "Summarize"}}`},
	}}
}

// The issue #117/#118 quick workflow templates (Code → Review → Summarize →
// Commit → Merge → Close ticket; reverted), kept to recognise unedited
// copies.

const reviewedCodeTemplate = `You are working on the project "{{.Project.Name}}"{{with .Project.RepoURL}} ({{.}}, branch {{$.Project.DefaultBranch}}){{end}}.
Request:
{{.Input}}

Look at the relevant code with the repository tools, decide on the smallest change that %s, then make it: write every change with the repository tools. End with a short list of the files you changed and anything the reviewer should check.`

const reviewedReviewTemplate = `Review the change proposed for this request to "{{.Project.Name}}". The pending changes follow as a diff; read more of the code with the repository tools if you need to.
Request:
{{.Input}}

The coder's notes:
{{step "Code"}}`

const reviewedSummaryTemplate = `Summarise the change below. Your reply is used as is as the git commit message and as the note sent to the person who filed the request, so write only the summary:
- first line: a commit subject in Conventional Commits form (%s: ...), at most 72 characters;
- a blank line;
- two to five short bullet points on what changed and why, in plain language.
Do not mention runs, branches, workflows, step names or the review.

Request:
{{.Input}}

Implementation:
{{step "Code"}}`

func reviewedQuick(name, goal, commitType string) Blueprint {
	return Blueprint{Name: name, Steps: []BlueprintStep{
		{Name: "Code", Template: fmt.Sprintf(reviewedCodeTemplate, goal), RepoAccess: "write"},
		{Name: "Review", Template: reviewedReviewTemplate, RepoAccess: "read"},
		{Name: "Summarize", Template: fmt.Sprintf(reviewedSummaryTemplate, commitType)},
		{Name: "Commit", Kind: "commit", Template: `{{step "Summarize"}}`},
		{Name: "Merge", Kind: "merge", Template: `{{step "Summarize"}}`},
		{Name: "Close ticket", Kind: "close_ticket", Template: `{{step "Summarize"}}`},
	}}
}
