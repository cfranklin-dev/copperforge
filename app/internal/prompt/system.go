package prompt

import "strings"

// WithProjectContext returns an agent's system prompt with the project
// context appended, so every model call made for a project carries it
// (issue #18). It returns system unchanged when the project has no context or
// when the rendered user prompt already contains it (a template that uses
// {{.Project.Context}}), so the context is never sent twice. A project that
// deploys to nodes also gets its settings in <deployment> tags (issue
// #126), which the base prompt's section on nodes refers to.
func WithProjectContext(system string, p Project, rendered string) string {
	ctx := strings.TrimSpace(p.Context)
	if strings.Contains(rendered, ctx) {
		ctx = ""
	}
	dep := strings.TrimSpace(p.Deployment)
	if ctx == "" && dep == "" {
		return system
	}
	var b strings.Builder
	if s := strings.TrimSpace(system); s != "" {
		b.WriteString(s)
		b.WriteString("\n\n")
	}
	if ctx != "" {
		b.WriteString("You are working on the project \"")
		b.WriteString(p.Name)
		b.WriteString("\". Its project context follows; use it to inform your work.\n<project_context>\n")
		b.WriteString(ctx)
		b.WriteString("\n</project_context>")
		if dep != "" {
			b.WriteString("\n\n")
		}
	}
	if dep != "" {
		// Issue #126: how the project deploys to nodes.
		b.WriteString("The project's deployment settings follow.\n<deployment>\n")
		b.WriteString(dep)
		b.WriteString("\n</deployment>")
	}
	return b.String()
}
