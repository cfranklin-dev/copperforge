// Package techprefs holds the administrator's tech preferences (issue
// #184): the language, framework, layout and other choices agents follow in
// new code. They are set for the whole instance in Settings; a project can
// replace single fields.
package techprefs

import (
	"encoding/json"
	"strings"
)

// Field is one preference.
type Field struct {
	Key, Label, Example string
	Long                bool // several lines
	Max                 int  // characters: every model call that writes code carries them
}

// Fields lists the preferences in the order they are shown and sent.
var Fields = []Field{
	{Key: "language", Label: "Language", Example: "Go 1.27", Max: 200},
	{Key: "framework", Label: "Framework", Example: "net/http with html/template and htmx", Max: 300},
	{Key: "database", Label: "Database", Example: "PostgreSQL, plain SQL, no ORM", Max: 300},
	{Key: "css", Label: "CSS and design", Example: "One hand-written stylesheet, system fonts, dark mode", Long: true, Max: 1500},
	{Key: "layout", Label: "Folder layout", Example: "cmd/<app>/ for entry points, internal/<area>/ for packages", Long: true, Max: 1500},
	{Key: "tooling", Label: "Dependencies, tests and tooling", Example: "Standard library first; table tests next to the code", Long: true, Max: 1500},
	{Key: "other", Label: "Anything else", Example: "Commit style, naming, languages of the interface", Long: true, Max: 3000},
}

// Prefs are preferences by field key; blank ones are left out.
type Prefs map[string]string

// Parse reads stored preferences; unknown fields are dropped, and text that
// is not JSON means none.
func Parse(text string) Prefs {
	var raw map[string]string
	_ = json.Unmarshal([]byte(text), &raw)
	p := Prefs{}
	for _, f := range Fields {
		if v := strings.TrimSpace(raw[f.Key]); v != "" {
			p[f.Key] = v
		}
	}
	return p
}

// String returns the preferences as stored; "" when there are none.
func (p Prefs) String() string {
	if len(p) == 0 {
		return ""
	}
	b, _ := json.Marshal(p) // a map of strings always marshals
	return string(b)
}

// Over returns base with the fields of p replacing its own.
func (p Prefs) Over(base Prefs) Prefs {
	out := Prefs{}
	for _, f := range Fields {
		if v := p[f.Key]; v != "" {
			out[f.Key] = v
		} else if v := base[f.Key]; v != "" {
			out[f.Key] = v
		}
	}
	return out
}

// Note lists the preferences for a prompt; "" when there are none.
func (p Prefs) Note() string {
	var b strings.Builder
	for _, f := range Fields {
		v := p[f.Key]
		switch {
		case v == "":
			continue
		case strings.Contains(v, "\n"):
			b.WriteString("- " + f.Label + ":\n  " + strings.ReplaceAll(v, "\n", "\n  ") + "\n")
		default:
			b.WriteString("- " + f.Label + ": " + v + "\n")
		}
	}
	return strings.TrimSpace(b.String())
}
