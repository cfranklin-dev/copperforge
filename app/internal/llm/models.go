// Package llm wraps the Anthropic Messages API for the run engine.
package llm

import (
	"slices"
	"strings"
)

// DefaultModel is used when nothing else is configured.
const DefaultModel = "claude-opus-5-5"

// Efforts lists every effort level the API accepts, lowest first.
var Efforts = []string{"low", "medium", "high", "xhigh", "max"}

// ValidEffort reports whether e is a known effort level.
func ValidEffort(e string) bool { return slices.Contains(Efforts, e) }

// Model describes what Copperforge knows about a model. Parameters are sent
// only where the model supports them, because unsupported ones return 400.
type Model struct {
	ID          string   `json:"id"`
	DisplayName string   `json:"display_name"`
	Efforts     []string `json:"efforts"`   // supported effort levels; empty = do not send effort
	Fallbacks   bool     `json:"fallbacks"` // server-side refusal fallbacks supported
	// TaskBudget: the model accepts output_config.task_budget (issue #59).
	TaskBudget bool `json:"task_budget"`
	// ContextEditing: the model accepts context editing (clear_tool_uses)
	// and server-side compaction (issue #58).
	ContextEditing bool `json:"context_editing"`
	// ProgressUpdates: text the model writes between tool calls comes back
	// as progress-update thinking blocks, readable with thinking display
	// "updates" (beta thinking-display-updates-2026-08-18; issue #62).
	ProgressUpdates bool `json:"progress_updates"`
}

// SupportsEffort reports whether effort level e can be sent to the model.
func (m Model) SupportsEffort(e string) bool { return slices.Contains(m.Efforts, e) }

// builtinModels is the curated list shown before the Models API is queried.
// Capability data for these comes from Anthropic's model documentation; the
// Models API (Settings → Test connection) refreshes effort support live.
var builtinModels = withFeatures([]Model{
	{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", Efforts: Efforts},
	{ID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5", Efforts: Efforts},
	{ID: "claude-haiku-5-5", DisplayName: "Claude Haiku 5.5", Efforts: Efforts},
	{ID: "claude-fable-5-2", DisplayName: "Claude Fable 5.2", Efforts: Efforts},
	{ID: "claude-opus-5", DisplayName: "Claude Opus 5", Efforts: Efforts},
	{ID: "claude-sonnet-5", DisplayName: "Claude Sonnet 5", Efforts: Efforts},
	{ID: "claude-opus-4-8", DisplayName: "Claude Opus 4.8", Efforts: Efforts},
})

// withFeatures sets the capability flags the Models API does not report.
func withFeatures(ms []Model) []Model {
	for i := range ms {
		ms[i].Fallbacks = fallbackModels[ms[i].ID]
		ms[i].TaskBudget = taskBudgetModels[ms[i].ID]
		ms[i].ContextEditing = contextEditingModels[ms[i].ID]
		ms[i].ProgressUpdates = progressUpdateModels[ms[i].ID]
	}
	return ms
}

// fallbackModels are the models that accept the server-side `fallbacks`
// parameter. The Models API does not report this, so it is kept here.
var fallbackModels = map[string]bool{
	"claude-fable-5-2":  true,
	"claude-fable-5-1":  true,
	"claude-opus-5-5":   true,
	"claude-opus-5":     true,
	"claude-sonnet-5-5": true,
}

// taskBudgetModels accept task budgets (beta task-budgets-2026-03-13).
// Claude Sonnet 5 does not.
var taskBudgetModels = map[string]bool{
	"claude-opus-5-5": true, "claude-opus-5": true, "claude-opus-4-8": true, "claude-opus-4-7": true,
	"claude-fable-5-2": true, "claude-fable-5-1": true, "claude-fable-5": true,
	"claude-sonnet-5-5": true, "claude-haiku-5-5": true,
}

// progressUpdateModels return text written between tool calls as
// progress-update thinking blocks, empty unless display is "updates".
var progressUpdateModels = map[string]bool{
	"claude-fable-5-2": true, "claude-fable-5-1": true, "claude-fable-5": true,
	"claude-opus-5-5": true, "claude-sonnet-5-5": true,
}

// contextEditingModels accept context editing and server-side compaction.
var contextEditingModels = map[string]bool{
	"claude-opus-5-5": true, "claude-opus-5": true, "claude-opus-4-8": true, "claude-opus-4-7": true, "claude-opus-4-6": true,
	"claude-fable-5-2": true, "claude-fable-5-1": true, "claude-fable-5": true,
	"claude-sonnet-5-5": true, "claude-sonnet-5": true, "claude-sonnet-4-6": true, "claude-haiku-5-5": true,
}

// Catalog merges the built-in list with models discovered via the API.
func Catalog(discovered []Model) []Model {
	out := slices.Clone(builtinModels)
	idx := map[string]int{}
	for i, m := range out {
		idx[m.ID] = i
	}
	for _, d := range withFeatures(slices.Clone(discovered)) {
		if i, ok := idx[d.ID]; ok {
			// Live data wins, except that a missing effort list must not erase
			// the known one (that would silently stop sending effort).
			if len(d.Efforts) == 0 {
				d.Efforts = out[i].Efforts
			}
			if d.DisplayName == "" {
				d.DisplayName = out[i].DisplayName
			}
			out[i] = d
			continue
		}
		idx[d.ID] = len(out)
		out = append(out, d)
	}
	return out
}

// Lookup finds a model in the catalog. Unknown IDs (e.g. typed by hand) get a
// conservative spec: no effort, fallbacks, task budget or context editing, so
// requests never 400 on them.
func Lookup(catalog []Model, id string) Model {
	for _, m := range catalog {
		if m.ID == id {
			return m
		}
	}
	return Model{ID: id, DisplayName: id}
}

// ValidModelID performs a light sanity check on a model identifier.
func ValidModelID(id string) bool {
	if id == "" || len(id) > 100 || !strings.HasPrefix(id, "claude-") {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '.' || r == '_' || r == '@') {
			return false
		}
	}
	return true
}
