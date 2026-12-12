package seed

import "copperforge/internal/profile"

// Merge conflict resolution (issue #102). The Resolve button on a
// project's Branches tab (and on a run whose merge failed) prepares a merge
// commit whose conflicting files hold both versions between conflict
// markers, then starts the project's "Resolve merge conflict" workflow from
// it: the built-in resolver (profile.Resolve) rewrites the files, a commit step (with an
// approval gate showing the diff) commits them, and a merge step merges the
// result into the default branch, which is then a fast-forward.

// ResolveWorkflowName is the name of a project's resolver workflow, an
// internal workflow (store.GlobalResolve) created on first use.
const ResolveWorkflowName = "Resolve merge conflict"

// ResolveConflictBlueprint is the resolver workflow. Its Resolve step runs
// the built-in resolver profile (profile.Resolve), not an agent (issue
// #122). It is not offered when creating workflows: it only works from the
// commit the Resolve button prepares.
func ResolveConflictBlueprint() Blueprint {
	return Blueprint{
		Key: "resolve-conflict", Name: ResolveWorkflowName,
		Description: "Internal: started by the Resolve button. Copperforge's built-in merge resolver combines both sides of each conflicting file, you approve the diff, and the result is merged into the default branch.",
		Steps: []BlueprintStep{
			{Name: "Resolve", Builtin: profile.Resolve, Template: "{{.Input}}", RepoAccess: "write"},
			{Name: "Commit", Kind: "commit", Template: `{{step "Resolve"}}`, Approval: true},
			{Name: "Merge", Kind: "merge"},
		},
	}
}
