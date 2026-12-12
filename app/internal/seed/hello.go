package seed

import "copperforge/internal/store"

// HelloWorldFlag is the settings key that records that the Hello World test
// project was created (issue #70), so it is created once and never comes
// back after being deleted.
const HelloWorldFlag = "seeded_hello_world"

// HelloWorldProject returns a local project (no remote, so nothing can be
// pushed anywhere) for trying Copperforge end to end.
func HelloWorldProject() store.Project {
	return store.Project{
		Name:          "Hello World",
		DefaultBranch: "main",
		Description:   "A sandbox project for testing Copperforge: run its workflow to check that agents, repository tools, commits and the live view work.",
		Context: `A throwaway test project created by Copperforge. It has no remote repository; everything stays in Copperforge's local copy.
Keep every change as small as possible: this project exists to exercise the pipeline, not to build a product.`,
	}
}

// HelloWorldWorkflow returns the test project's workflow and its steps: the
// Coder writes a hello world program with the repository tools and a
// commit step saves it to the run branch. It costs one short model call.
func HelloWorldWorkflow() (store.Workflow, []store.Step) {
	wf := store.Workflow{
		Name:        "Hello world",
		Description: "Smoke test: writes a tiny hello world program into the repository and commits it to the run branch. Leave the input empty or name a language.",
	}
	steps := []store.Step{
		{Name: "Write", AgentName: "Coder", RepoAccess: store.RepoWrite, PromptTemplate: helloTemplate},
		{Name: "Commit", Kind: store.StepCommit, PromptTemplate: `Add a hello world program (run {{.Run.ID}})`},
	}
	return wf, steps
}

const helloTemplate = `Create the smallest possible hello world program for "{{.Project.Name}}" with the repository tools: one source file that prints "Hello, world!" and a readme.md with one line on how to run it. Nothing else: no tests, no build files unless the language needs one.
{{with .Input}}Language or extra instructions: {{.}}{{else}}Use Python.{{end}}`
