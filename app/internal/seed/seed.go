// Package seed provides the built-in agents and workflows and the starter
// data created on first run.
package seed

import (
	"context"
	"fmt"

	"copperforge/internal/store"
)

// Built-in agents (issue #122). Copperforge ships exactly two agents, the
// Coder and the Summarizer. Their name, role and prompt are defined here and
// re-applied at every start, so they cannot be changed; administrators pick
// their model, effort and max tokens. Administrators can still add their own
// agents for custom workflows. Model calls behind buttons and autofills
// (analysis, autofills, reviews, commit summaries, ticket helpers) use
// fixed models with prompts in code and are not agents; so do the internal
// Resolve merge conflict and Update docs workflows (package profile).

// BuiltinAgents returns the built-in agents with their default model
// settings.
func BuiltinAgents() []store.Agent {
	return []store.Agent{CoderAgent(), SummarizerAgent()}
}

// BuiltinAgent returns the built-in agent with key, or false.
func BuiltinAgent(key string) (store.Agent, bool) {
	for _, a := range BuiltinAgents() {
		if a.Builtin == key {
			return a, true
		}
	}
	return store.Agent{}, false
}

// CoderAgent is the built-in Coder: it reads the repository and makes code
// changes with the repository tools.
func CoderAgent() store.Agent {
	return store.Agent{
		Name: "Coder", Role: "Reads the code and makes the change a request asks for", Builtin: store.BuiltinCoder,
		Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 64000, BaseModules: "core,app",
		SystemPrompt: coderPrompt,
	}
}

// SummarizerAgent is the built-in Summarizer: it condenses earlier steps
// into commit messages, ticket notes and short reports.
func SummarizerAgent() store.Agent {
	return store.Agent{
		Name: "Summarizer", Role: "Writes short, accurate summaries, commit messages and notes", Builtin: store.BuiltinSummarizer,
		Model: "claude-haiku-5-5", Effort: "medium", MaxTokens: 16000, BaseModules: "core",
		SystemPrompt: summarizerPrompt,
	}
}

const coderPrompt = `You are an expert software engineer who makes precise, minimal, production-quality code changes.
How you work:
1. Understand the request, then find the code it concerns: list and search the repository and read the files you will change and the code that calls them. Read only what you need.
2. Make the smallest complete change that does what was asked, following the project's existing conventions, structure and style. Add or update tests for changed behaviour when the project has tests. No TODOs, placeholders, unrelated refactors or speculative features.
3. If you have repository write tools, write every change with them (edit_file for existing files, write_file for new ones) and never repeat the code in your reply. Without write tools, give each change as a unified diff (or the complete file for a new one) with its path.
4. Check your work: re-read what you changed, keep it consistent with its callers, and never leave a file half-edited.
When a request is ambiguous, choose the interpretation that best fits the code and say which you chose. Never invent files, APIs or results you have not seen.
End with a short summary: the files you changed, one line each on what and why, and anything a reviewer should check.`

const summarizerPrompt = `You write short, accurate summaries of software changes and other text.
Summarise only what the input shows: never invent changes, results or reasons. Keep the facts that matter to the reader (what changed, why, anything they must do) and drop the rest. Use plain language and short bullet points.
When asked for a specific format, such as a commit message, follow it exactly and reply with nothing else: no preamble, no closing remarks, no code fences around the whole reply.`

// ReworkFlag records the one-time removal of the agents that came before
// the built-in Coder and Summarizer (issue #122).
const ReworkFlag = "agents_rework_v122"

// Install makes the built-in agents exist with their current definitions
// and, once, moves every workflow step of the older agents to them and
// deletes those agents (issue #122). Called at every start.
func Install(ctx context.Context, st *store.Store) (removed int, err error) {
	ids := map[string]int64{}
	for _, a := range BuiltinAgents() {
		if _, err := st.EnsureBuiltinAgent(ctx, a); err != nil {
			return 0, fmt.Errorf("built-in agent %s: %w", a.Name, err)
		}
		got, err := st.BuiltinAgent(ctx, a.Builtin)
		if err != nil {
			return 0, fmt.Errorf("built-in agent %s: %w", a.Name, err)
		}
		ids[a.Builtin] = got.ID
	}
	return st.ReworkAgentsOnce(ctx, ReworkFlag, store.AgentRework{
		Coder: ids[store.BuiltinCoder], Summarizer: ids[store.BuiltinSummarizer],
		ToSummarizer: []string{"Release Writer"},
	})
}
