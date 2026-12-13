package prompt

import (
	"strings"
	"testing"
)

func TestWithProjectContext(t *testing.T) {
	p := Project{Name: "Shop", Context: "  Go service\n"}
	got := WithProjectContext("Be terse.", p, "Do X")
	if !strings.HasPrefix(got, "Be terse.\n\n") || !strings.Contains(got, `project "Shop"`) ||
		!strings.HasSuffix(got, "<project_context>\nGo service\n</project_context>") {
		t.Fatalf("got %q", got)
	}
	if got := WithProjectContext("", p, "Do X"); !strings.HasPrefix(got, "You are working on") {
		t.Fatalf("empty system: %q", got)
	}
	if got := WithProjectContext("Be terse.", Project{Name: "Shop"}, "Do X"); got != "Be terse." {
		t.Fatalf("no context: %q", got)
	}
	if got := WithProjectContext("Be terse.", p, "Context:\nGo service\nDo X"); got != "Be terse." {
		t.Fatalf("context already in prompt: %q", got)
	}
}

// TestWithDeployment checks the <deployment> block (issue #126): after the
// context, alone when there is no context, and kept when the rendered
// prompt already holds the context.
func TestWithDeployment(t *testing.T) {
	p := Project{Name: "Shop", Context: "Go service", Deployment: "Deployment type: static site."}
	got := WithProjectContext("Be terse.", p, "Do X")
	if !strings.Contains(got, "</project_context>\n\nThe project's deployment settings follow.\n<deployment>\nDeployment type: static site.\n</deployment>") {
		t.Fatalf("got %q", got)
	}
	got = WithProjectContext("Be terse.", p, "Do X with Go service")
	if strings.Contains(got, "<project_context>") || !strings.HasSuffix(got, "</deployment>") {
		t.Fatalf("context in the prompt: %q", got)
	}
	p.Context = ""
	if got := WithProjectContext("", p, ""); !strings.HasPrefix(got, "The project's deployment settings follow.") {
		t.Fatalf("no context: %q", got)
	}
}

// TestWithMadeIn checks the footer instruction (issue #189): last, after
// the context and deployment, alone when there is neither, absent when off.
func TestWithMadeIn(t *testing.T) {
	p := Project{Name: "Shop", Context: "Go service", Deployment: "Deployment type: static site.", MadeIn: true}
	got := WithProjectContext("Be terse.", p, "Do X")
	if !strings.HasSuffix(got, "</deployment>\n\n"+MadeInNote) || !strings.Contains(got, MadeInURL) {
		t.Fatalf("got %q", got)
	}
	if got := WithProjectContext("Be terse.", Project{Name: "Shop", MadeIn: true}, "Do X"); got != "Be terse.\n\n"+MadeInNote {
		t.Fatalf("alone: %q", got)
	}
	p.MadeIn = false
	if got := WithProjectContext("Be terse.", p, "Do X"); strings.Contains(got, "made_in_footer") {
		t.Fatalf("off: %q", got)
	}
}

// TestWithTechPrefs (issue #184): after the deployment, before the footer,
// and alone when there is nothing else.
func TestWithTechPrefs(t *testing.T) {
	p := Project{Name: "Shop", Deployment: "static site.", TechPrefs: "- Language: Go", MadeIn: true}
	if got := WithProjectContext("Be terse.", p, ""); !strings.Contains(got, "</deployment>\n\n"+techIntro+"\n<tech_preferences>\n- Language: Go\n</tech_preferences>\n\n"+MadeInNote) {
		t.Fatalf("got %q", got)
	}
	if got := WithProjectContext("Be terse.", Project{TechPrefs: "- Language: Go"}, ""); !strings.HasPrefix(got, "Be terse.\n\n"+techIntro) {
		t.Fatalf("alone: %q", got)
	}
}
