package prompt

import (
	"embed"
	"slices"
	"strings"
)

// The implicit system prompt every Copperforge model call starts from (issue
// #40) is assembled from modules that each agent chooses (issue #53), always
// followed by an "Additional requirements" section that holds the agent's own
// prompt or a feature's instructions.
//
//go:embed base/*.md
var baseFS embed.FS

// Module is one optional part of the base prompt.
type Module struct {
	Key, Name, Description string
	file                   string
}

// Modules lists the base prompt modules in the order they are assembled.
var Modules = []Module{
	{Key: "core", Name: "Core and security", file: "base/core.md",
		Description: "Who the agent is, security requirements, and how to behave as a Copperforge step."},
	{Key: "app", Name: "Building applications", file: "base/app.md",
		Description: "The default stack and deliverables for new applications (FastAPI, SQLite, HTMX, Docker Compose)."},
	{Key: "copperforge", Name: "Copperforge operations", file: "base/copperforge.md",
		Description: "Operating, administering, troubleshooting and changing Copperforge itself."},
}

// AllModules is the module selection of agents created before issue #53 and
// the default for new ones: every module.
const AllModules = "core,app,copperforge"

// noExtras fills the additional requirements when the caller adds nothing.
const noExtras = "None for this agent."

// read returns an embedded module file; they are compiled in, so a failure
// is a programming error.
func read(file string) string {
	b, err := baseFS.ReadFile(file)
	if err != nil {
		panic(err)
	}
	return strings.ReplaceAll(string(b), "\r\n", "\n")
}

// ParseModules returns the known module keys in s (comma-separated), in
// assembly order and without duplicates. Unknown keys are dropped. An empty
// selection means every module (the default); an agent that wants none opts
// out of the base prompt instead (issue #44).
func ParseModules(s string) []string {
	if strings.TrimSpace(s) == "" {
		s = AllModules
	}
	want := strings.Split(s, ",")
	for i := range want {
		want[i] = strings.TrimSpace(want[i])
	}
	var out []string
	for _, m := range Modules {
		if slices.Contains(want, m.Key) {
			out = append(out, m.Key)
		}
	}
	return out
}

// NormalizeModules returns s as a canonical comma-separated module list.
func NormalizeModules(s string) string { return strings.Join(ParseModules(s), ",") }

// Base returns the static part of the system prompt for a module selection:
// the chosen modules and the heading of the additional requirements, ending
// in a blank line. It depends only on the selection, never on the agent or
// project, so it is sent as its own cached system block (issue #51) shared
// by every agent with the same modules.
func Base(modules string) string {
	var b strings.Builder
	for _, key := range ParseModules(modules) {
		for _, m := range Modules {
			if m.Key == key {
				b.WriteString(read(m.file))
			}
		}
	}
	// Always: how projects deploy to nodes (issue #126).
	b.WriteString(read("base/runtime.md"))
	b.WriteString(strings.TrimSpace(read("base/tail.md")))
	b.WriteString("\n\n")
	return b.String()
}

// WithBase returns the full base prompt (every module) with extra (an
// agent's own system prompt, or a feature's instructions) as its additional
// requirements. The base is plain text, never parsed as a template, so its
// literal {{ ... }} examples stay as written.
func WithBase(extra string) string {
	return System(extra, false)
}

// System returns the system prompt for an agent with every module:
// WithBase(extra), or extra on its own when skipBase is set (an agent that
// opted out of the base prompt, issue #44).
func System(extra string, skipBase bool) string {
	return SystemFor(AllModules, extra, skipBase)
}

// SystemFor returns the system prompt for an agent with the given modules:
// Base(modules) followed by extra, or extra alone when skipBase is set.
func SystemFor(modules, extra string, skipBase bool) string {
	extra = strings.TrimSpace(extra)
	if skipBase {
		return extra
	}
	if extra == "" {
		extra = noExtras
	}
	return Base(modules) + extra
}

// CachePrefix is the static prefix of a SystemFor result to cache on its own
// (issue #51): Base(modules), or "" when the agent skips the base prompt.
func CachePrefix(modules string, skipBase bool) string {
	if skipBase {
		return ""
	}
	return Base(modules)
}
