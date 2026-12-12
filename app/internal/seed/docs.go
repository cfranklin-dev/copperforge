package seed

import "copperforge/internal/profile"

// Project documentation (issue #105). Every project gets an "Update docs"
// workflow: the built-in docs writer (profile.Docs) reads the code on the default branch and keeps
// three Markdown files in DocsDir up to date, and commit and merge steps
// publish them on the default branch, which the Docs tab shows. Its
// Regenerate button starts it; projects that opt in (issue #180) also get a
// run after every merge into the default branch.

// DocsWorkflowName is the name of a project's docs workflow, an internal
// workflow (store.GlobalDocs). Runs of a workflow with this name never
// start another docs run when merged.
const DocsWorkflowName = profile.DocsWorkflowName

// DocsDir is the repository directory the documentation lives in.
const DocsDir = profile.DocsDir

// DocPage is one documentation file of DocsDir.
type DocPage struct {
	Key, Title, Path, About string
}

// DocPages returns the documentation files, in the Docs tab's order.
func DocPages() []DocPage {
	return []DocPage{
		{"api", "API", DocsDir + "/api.md", "every HTTP/API endpoint the project exposes"},
		{"admin", "Administration", DocsDir + "/admin.md", "installing, configuring, deploying, operating and backing up the project"},
		{"user", "User guide", DocsDir + "/user.md", "using the project as an end user"},
	}
}

// DocsBlueprint is a project's docs workflow. Its step runs the built-in
// docs profile, not an agent (issue #122). It has no approval gate (an
// automatic run waiting for approval would hold up the project's other
// runs) and publishes itself: gitrepo.RunWorkspace lets a docs run write only
// in DocsDir.
func DocsBlueprint() Blueprint {
	return Blueprint{
		Key: "update-docs", Name: DocsWorkflowName,
		Description: "Started by the Docs tab, and after every merge into the default branch where that is turned on: Copperforge's built-in docs writer updates " + DocsDir + "/ (api.md, admin.md, user.md) from the code and publishes them on the default branch.",
		Steps: []BlueprintStep{
			{Name: "Write docs", Builtin: profile.Docs, Template: docsTemplate, RepoAccess: "write"},
			{Name: "Commit", Kind: "commit", Template: `{{step "Write docs"}}`},
			{Name: "Publish", Kind: "merge", Template: `{{step "Write docs"}}`},
		},
	}
}

const docsTemplate = `Update the documentation of the project "{{.Project.Name}}" in ` + DocsDir + `/ so it matches the code on the default branch {{.Project.DefaultBranch}}.

{{.Input}}`
