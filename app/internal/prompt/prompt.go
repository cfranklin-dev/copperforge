// Package prompt renders workflow step prompt templates.
//
// Templates use Go text/template syntax. Available data:
//
//	{{.Input}}              the run input (task description, webhook payload summary…)
//	{{.Vars.name}}          a workflow variable (also {{var "name"}})
//	{{.Previous}}           output of the most recent step that ran ("" for the first)
//	{{.Project.Name}}       also .RepoURL, .DefaultBranch, .Description, .Context
//	{{.Workflow.Name}}
//	{{.Run.ID}} {{.Run.Trigger}}
//	{{.Run.TicketID}}       ticket that started the run (0 = none)
//	{{.Run.MergeCommit}}    commit made by the run's last merge step ("" = none yet)
//	{{step "Plan"}}         output of an earlier step, by name ("" if it was skipped)
//
// A step condition is a single template expression without braces, such as
// `eq .Vars.mode "full"` or `contains (step "Review") "CHANGES REQUESTED"`.
// The step runs when the expression is true by template rules: true, a
// non-empty string, a non-zero number.
package prompt

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"text/template"
)

// MaxOutput caps a rendered prompt (characters) to protect the API budget.
const MaxOutput = 2_000_000

// Project is the project data visible to templates.
type Project struct {
	Name, RepoURL, DefaultBranch, Description, Context string
	// Deployment describes how the project deploys to nodes ("" = it does
	// not; store.DeploymentNote). WithProjectContext adds it to system
	// prompts (issue #126).
	Deployment string
	// MadeIn asks agents to keep a "Made in Copperforge" footer on the
	// project's web app (issue #189; on unless the project opts out).
	// WithProjectContext adds the instruction.
	MadeIn bool
	// TechPrefs are the administrator's tech preferences that apply to the
	// project (issue #184, store.TechPrefsNote); set for the calls that
	// write or plan code.
	TechPrefs string
}

// Data is the template input for one step.
type Data struct {
	Input    string
	Previous string
	Project  Project
	Workflow struct{ Name string }
	Run      struct {
		ID          int64
		Trigger     string
		TicketID    int64  // ticket that started the run; 0 = none (issue #36)
		MergeCommit string // commit made by the run's last merge step; "" = none
	}
	// Steps maps earlier step names to their outputs, in order.
	Steps map[string]string
	// Vars holds the run's workflow variables.
	Vars map[string]string
}

// Variables documents the template variables for the UI.
var Variables = []struct{ Expr, Help string }{
	{"{{.Input}}", "Run input"},
	{"{{.Previous}}", "Previous step output"},
	{`{{step "Plan"}}`, "Output of a named earlier step"},
	{"{{.Project.Name}}", "Project name"},
	{"{{.Project.Context}}", "Project context notes"},
	{"{{.Project.RepoURL}}", "Repository URL"},
	{"{{.Project.DefaultBranch}}", "Default branch"},
	{"{{.Workflow.Name}}", "Workflow name"},
	{"{{.Run.ID}}", "Run number"},
	{"{{.Run.TicketID}}", "Ticket that started the run (0 = none)"},
	{"{{.Run.MergeCommit}}", "Commit made by the run's last merge step"},
}

// VarExpr returns the template expression for a workflow variable.
func VarExpr(name string) string { return "{{.Vars." + name + "}}" }

func parse(tmpl string, d Data, strict bool) (*template.Template, error) {
	funcs := template.FuncMap{
		"step": func(name string) (string, error) {
			out, ok := d.Steps[name]
			if !ok {
				return "", fmt.Errorf("no earlier step named %q", name)
			}
			return out, nil
		},
		"var": func(name string) (string, error) {
			v, ok := d.Vars[name]
			if !ok {
				return "", fmt.Errorf("no variable named %q", name)
			}
			return v, nil
		},
		"trim":      strings.TrimSpace,
		"upper":     strings.ToUpper,
		"lower":     strings.ToLower,
		"contains":  strings.Contains,
		"hasPrefix": strings.HasPrefix,
		"hasSuffix": strings.HasSuffix,
	}
	t := template.New("prompt").Funcs(funcs)
	if strict {
		t = t.Option("missingkey=error")
	}
	return t.Parse(tmpl)
}

type limitedBuffer struct {
	bytes.Buffer
	max int
}

var errTooLong = errors.New("rendered prompt is too long")

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.max {
		return 0, errTooLong
	}
	return b.Buffer.Write(p)
}

// ErrEmptyOutput is returned by Render when the template renders to nothing.
var ErrEmptyOutput = errors.New("rendered prompt is empty")

// Render executes tmpl with d.
func Render(tmpl string, d Data) (string, error) {
	t, err := parse(tmpl, d, true)
	if err != nil {
		return "", cleanErr(err)
	}
	buf := &limitedBuffer{max: MaxOutput}
	if err := t.Execute(buf, d); err != nil {
		return "", cleanErr(err)
	}
	out := strings.TrimSpace(buf.String())
	if out == "" {
		return "", ErrEmptyOutput
	}
	return out, nil
}

// Validate checks that tmpl parses and only references earlier steps.
func Validate(tmpl string, earlierSteps []string) error {
	return ValidateWith(tmpl, earlierSteps, nil)
}

// ValidateWith checks that tmpl parses and only references earlier steps and
// the given workflow variables.
func ValidateWith(tmpl string, earlierSteps, vars []string) error {
	if strings.TrimSpace(tmpl) == "" {
		return errors.New("prompt template is empty")
	}
	_, err := Render(tmpl, sample(earlierSteps, vars))
	return err
}

// sample returns placeholder data for validation.
func sample(earlierSteps, vars []string) Data {
	steps := map[string]string{}
	for _, n := range earlierSteps {
		steps[n] = "(output of " + n + ")"
	}
	vals := map[string]string{}
	for _, n := range vars {
		vals[n] = "(value of " + n + ")"
	}
	d := Data{Input: "input", Previous: "previous", Steps: steps, Vars: vals,
		Project: Project{Name: "p", Context: "c", RepoURL: "r", DefaultBranch: "main", Description: "d"}}
	d.Workflow.Name = "w"
	d.Run.ID = 1
	d.Run.Trigger = "manual"
	d.Run.TicketID = 1
	d.Run.MergeCommit = "0123456789abcdef0123456789abcdef01234567"
	return d
}

// MaxCondition caps the length of a step condition.
const MaxCondition = 500

// Condition evaluates a step condition. An empty condition is always true.
func Condition(expr string, d Data) (bool, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return true, nil
	}
	if err := checkCondition(expr); err != nil {
		return false, err
	}
	t, err := parse("{{if "+expr+"}}1{{end}}", d, true)
	if err != nil {
		return false, cleanErr(err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, d); err != nil {
		return false, cleanErr(err)
	}
	return buf.String() == "1", nil
}

// ValidateCondition checks that a step condition parses and only references
// earlier steps and the given variables.
func ValidateCondition(expr string, earlierSteps, vars []string) error {
	_, err := Condition(expr, sample(earlierSteps, vars))
	return err
}

func checkCondition(expr string) error {
	switch {
	case len(expr) > MaxCondition:
		return fmt.Errorf("condition is too long (%d characters max)", MaxCondition)
	case strings.Contains(expr, "{{") || strings.Contains(expr, "}}"):
		return errors.New(`write the condition without {{ }}, for example: eq .Vars.mode "full"`)
	case strings.ContainsAny(expr, "\r\n"):
		return errors.New("condition must be a single line")
	}
	return nil
}

// cleanErr strips the template name prefix for friendlier messages.
func cleanErr(err error) error {
	msg := strings.TrimPrefix(err.Error(), "template: ")
	msg = strings.TrimPrefix(msg, "prompt:")
	return errors.New(strings.TrimSpace(msg))
}
