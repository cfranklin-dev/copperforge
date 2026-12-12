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
