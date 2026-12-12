package prompt

import (
	"strings"
	"testing"
)

func TestRender(t *testing.T) {
	d := Data{Input: "Add login", Previous: "prev", Steps: map[string]string{"Plan": "1. do it"}}
	d.Project.Name = "Shop"
	out, err := Render(`Project {{.Project.Name}}: {{.Input}}
Plan: {{step "Plan"}} / {{.Previous}}`, d)
	if err != nil {
		t.Fatal(err)
	}
	if out != "Project Shop: Add login\nPlan: 1. do it / prev" {
		t.Fatalf("got %q", out)
	}
}

func TestValidate(t *testing.T) {
	cases := []struct {
		tmpl    string
		earlier []string
		wantErr string
	}{
		{`{{.Input}}`, nil, ""},
		{`{{step "Plan"}}`, []string{"Plan"}, ""},
		{`{{step "Review"}}`, []string{"Plan"}, `no earlier step named "Review"`},
		{`{{.Nope}}`, nil, "Nope"},
		{`{{.Input`, nil, "unclosed action"},
		{`   `, nil, "empty"},
	}
	for _, c := range cases {
		err := Validate(c.tmpl, c.earlier)
		if c.wantErr == "" && err != nil {
			t.Errorf("%q: unexpected error %v", c.tmpl, err)
		}
		if c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
			t.Errorf("%q: error %v, want %q", c.tmpl, err, c.wantErr)
		}
	}
}

func TestRenderLimit(t *testing.T) {
	d := Data{Input: strings.Repeat("x", MaxOutput+1)}
	if _, err := Render(`{{.Input}}`, d); err == nil {
		t.Fatal("expected length error")
	}
}

func TestVars(t *testing.T) {
	d := Data{Vars: map[string]string{"mode": "full", "target": "api"}}
	out, err := Render(`{{.Vars.mode}} {{var "target"}}{{if eq .Vars.mode "full"}} all{{end}}`, d)
	if err != nil {
		t.Fatal(err)
	}
	if out != "full api all" {
		t.Fatalf("got %q", out)
	}
	if err := ValidateWith(`{{.Vars.mode}}`, nil, []string{"mode"}); err != nil {
		t.Fatalf("declared variable rejected: %v", err)
	}
	if err := ValidateWith(`{{.Vars.mdoe}}`, nil, []string{"mode"}); err == nil {
		t.Fatal("undeclared variable accepted")
	}
	if err := ValidateWith(`{{var "nope"}}`, nil, []string{"mode"}); err == nil || !strings.Contains(err.Error(), `no variable named "nope"`) {
		t.Fatalf("var func error = %v", err)
	}
}

func TestCondition(t *testing.T) {
	d := Data{Vars: map[string]string{"mode": "full", "empty": ""}, Steps: map[string]string{"Review": "CHANGES REQUESTED: fix x"}}
	cases := []struct {
		expr    string
		want    bool
		wantErr string
	}{
		{"", true, ""},
		{`eq .Vars.mode "full"`, true, ""},
		{`ne .Vars.mode "full"`, false, ""},
		{`.Vars.empty`, false, ""},
		{`.Vars.mode`, true, ""},
		{`contains (step "Review") "CHANGES REQUESTED"`, true, ""},
		{`and (eq .Vars.mode "full") (not .Vars.empty)`, true, ""},
		{`eq .Vars.nope "x"`, false, "nope"},
		{`{{eq .Vars.mode "full"}}`, false, "without {{ }}"},
		{"eq .Vars.mode\n\"full\"", false, "single line"},
		{`eq .Vars.mode "full"}}{{.Input`, false, "without {{ }}"},
	}
	for _, c := range cases {
		got, err := Condition(c.expr, d)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%q: error %v, want %q", c.expr, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%q = %v, %v; want %v", c.expr, got, err, c.want)
		}
	}
	if err := ValidateCondition(`eq (step "Plan") "x"`, []string{"Plan"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := ValidateCondition(`eq (step "Later") "x"`, []string{"Plan"}, nil); err == nil {
		t.Fatal("reference to a later step accepted")
	}
}
