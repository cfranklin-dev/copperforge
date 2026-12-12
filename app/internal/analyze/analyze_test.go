package analyze

import (
	"strings"
	"testing"
	"time"

	"copperforge/internal/gitrepo"
)

// TestSystemPrompt checks the analysis prompt: the core base module, the
// model's short persona (issue #52) and the task.
func TestSystemPrompt(t *testing.T) {
	sys, err := SystemPrompt(time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sys, "Friday, November 20, 2026") || !strings.Contains(sys, "<description>") ||
		!strings.HasSuffix(sys, "</deployment_context>") {
		t.Fatalf("system prompt: %.300q … %q", sys, sys[len(sys)-200:])
	}
	if !strings.HasPrefix(sys, CachePrefix()+"You are Claude Sonnet 5.5") || strings.Contains(sys, "## 10. Copperforge") {
		t.Fatalf("system prompt does not start from the core base: %.200q", strings.TrimPrefix(sys, CachePrefix()))
	}
	if strings.Contains(sys, "claude_behavior") || len(sys) > 40_000 {
		t.Fatalf("system prompt too long (%d) or a consumer prompt", len(sys))
	}
}

func TestPrompt(t *testing.T) {
	imp := gitrepo.Imported{DefaultBranch: "main", Commit: "abc", Tree: []string{"README.md", "main.go"}, TreeTotal: 5,
		Context: "## README.md\n\nShop", Manifests: "## go.mod\n\nmodule shop"}
	got := Prompt(Project{Name: "Shop", RepoURL: "https://x/shop.git"}, imp)
	for _, want := range []string{"Name: Shop", "Repository: https://x/shop.git", "Branch: main at abc",
		`<file_listing files="5" shown="2">` + "\nREADME.md\nmain.go\n</file_listing>", "<documentation>\n## README.md", "<build_files>\n## go.mod"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
}

func TestParse(t *testing.T) {
	d, c := Parse("Sure.\n<description>  A web\nshop. </description>\n<context>\n# Shop\n\nGo.\n</context>\ntrailing")
	if d != "A web shop." || c != "# Shop\n\nGo." {
		t.Fatalf("tagged: %q %q", d, c)
	}
	if d, c := Parse("# Just markdown"); d != "" || c != "# Just markdown" {
		t.Fatalf("untagged: %q %q", d, c)
	}
	if _, c := Parse("<context>" + strings.Repeat("x", MaxContext+10)); len([]rune(c)) > MaxContext {
		t.Fatalf("context not capped: %d", len(c))
	}
}
