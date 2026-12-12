package seed

import "copperforge/internal/profile"

// BuildWorkflowName is the name of a project's Initial build workflow, an
// internal workflow (store.GlobalBuild) the new-project wizard (issue #125)
// creates and starts once.
const BuildWorkflowName = "Initial build"

// BuildBlueprint is the Initial build workflow. Its Build step runs the
// built-in app builder profile (profile.Build), not an agent. It commits
// and merges without an approval gate, so the first version reaches the
// default (dev) branch and, through the usual after-merge path, the dev
// node; the administrator confirmed the build on the wizard.
func BuildBlueprint() Blueprint {
	return Blueprint{
		Key: "initial-build", Name: BuildWorkflowName,
		Description: "Internal: started once by the new-project wizard. Copperforge's built-in app builder writes the first version of the app from the confirmed specification, commits it and merges it into the default branch, which deploys it to the dev node when deployments are on.",
		Steps: []BlueprintStep{
			{Name: "Build", Builtin: profile.Build, Template: "{{.Input}}", RepoAccess: "write"},
			{Name: "Commit", Kind: "commit", Template: `{{step "Build"}}`},
			{Name: "Merge", Kind: "merge"},
		},
	}
}

// ImportWorkflowName is the name of a project's Import workflow, an
// internal workflow (store.GlobalImport) the import wizard (issue #170)
// starts.
const ImportWorkflowName = "Import"

// ImportBlueprint is the Import workflow. Its Rework step runs the
// built-in importer profile (profile.Import) with repository write access
// and dev node tools: it reworks the repository to fit Copperforge and
// proves it with import_verify (tests in a test container, then a reviewed
// dev deployment of the run branch). The Commit step saves what is left.
// It never merges: the administrator approves the verified commit on the
// import page.
func ImportBlueprint() Blueprint {
	return Blueprint{
		Key: "import", Name: ImportWorkflowName,
		Description: "Internal: started by the import wizard. Copperforge's built-in importer reworks the repository to run on Copperforge, tests it in a test container and on the dev node, and commits it to its run branch; the administrator merges it from the import page.",
		Steps: []BlueprintStep{
			{Name: "Rework", Builtin: profile.Import, Template: "{{.Input}}", RepoAccess: "write", NodeTools: true},
			{Name: "Commit", Kind: "commit", Template: `{{step "Rework"}}`},
		},
	}
}

// ReconcileBlueprint is the Reconcile workflow, an internal workflow
// (store.GlobalReconcile) the reconcile page (issue #178) starts: like
// Import, with the built-in reconciler profile. It never merges and never
// changes the container template: the administrator accepts both on the
// reconcile page.
func ReconcileBlueprint() Blueprint {
	return Blueprint{
		Key: "reconcile", Name: "Reconcile",
		Description: "Internal: started by a project's Reconcile page. Copperforge's built-in reconciler brings the repository in line with how Copperforge runs projects, tests it on the dev node with the proposed containers, and commits it to its run branch; the administrator accepts the changes and the containers on that page.",
		Steps: []BlueprintStep{
			{Name: "Rework", Builtin: profile.Reconcile, Template: "{{.Input}}", RepoAccess: "write", NodeTools: true},
			{Name: "Commit", Kind: "commit", Template: `{{step "Rework"}}`},
		},
	}
}
