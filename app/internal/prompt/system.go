package prompt

import "strings"

// WithProjectContext returns an agent's system prompt with the project
// context appended, so every model call made for a project carries it
// (issue #18). It returns system unchanged when the project has no context or
// when the rendered user prompt already contains it (a template that uses
// {{.Project.Context}}), so the context is never sent twice. A project that
// deploys to nodes also gets its settings in <deployment> tags (issue
// #126), which the base prompt's section on nodes refers to. With MadeIn set
// it ends with the footer instruction (issue #189).
func WithProjectContext(system string, p Project, rendered string) string {
	ctx := strings.TrimSpace(p.Context)
	if strings.Contains(rendered, ctx) {
		ctx = ""
	}
	dep := strings.TrimSpace(p.Deployment)
	if ctx == "" && dep == "" && !p.MadeIn {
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
	if p.MadeIn {
		if ctx != "" || dep != "" {
			b.WriteString("\n\n")
		}
		b.WriteString(MadeInNote)
	}
	return b.String()
}

// MadeInURL is where the "Made in Copperforge" footer links to (issue #189).
const MadeInURL = "https://github.com/cfranklin-dev/copperforge"

// MadeInNote asks agents to keep the "Made in Copperforge" footer on a
// project's web app. Projects can turn it off (projects.made_in_off).
const MadeInNote = "<made_in_footer>\n" +
	"Every HTML page of this project's web app ends with a small footer line reading \"Made in Copperforge\", where the word Copperforge links to " + MadeInURL + ". " +
	"When you create or change the pages of a web app with a user interface, add this footer if it is missing (once, in the shared layout or base template where there is one), keep it when you rework pages, and style it quietly to fit the app's design. " +
	"Leave it out of anything that is not an HTML page (APIs, command-line tools, libraries, emails, files the app generates). The project's administrator can turn this footer off in the project's settings.\n" +
	"</made_in_footer>"
