package prompt

import (
	"strings"
	"testing"
)

// TestWithBase checks issue #40: every system prompt starts from the
// implicit Copperforge base prompt, with the caller's requirements in its last
// section.
func TestWithBase(t *testing.T) {
	got := WithBase("  You review code.\n")
	if !strings.HasPrefix(got, "# System Prompt: Secure Lightweight Full-Stack Engineer and Copperforge Manager\n") {
		t.Fatalf("base prompt missing: %.120s", got)
	}
	if !strings.HasSuffix(got, "\n\nYou review code.") {
		t.Fatalf("extras not at the end: %q", got[len(got)-200:])
	}
	for _, h := range []string{"\n## 11. Additional requirements\n", "\n## R. Running inside Copperforge\n",
		"\n## 4. Security requirements\n", "\n### 1.2 Testing only when asked\n", "\n## 10. Copperforge\n"} {
		if !strings.Contains(got, h) {
			t.Fatalf("base prompt section %q missing", h)
		}
	}
	// Literal template examples in the base survive: it is never parsed as a template.
	if !strings.Contains(got, `{{ csrf_token }}`) || !strings.Contains(got, `{{step "Name"}}`) {
		t.Fatal("template examples in the base prompt were altered")
	}
	empty := WithBase(" \n")
	if !strings.HasSuffix(empty, "\n\n"+noExtras) {
		t.Fatalf("empty extras: %q", empty[len(empty)-200:])
	}
	if strings.Contains(got, "\r") || strings.Contains(got, "\n\n\n") {
		t.Fatal("CR or triple newline in the prompt")
	}
}

// TestModules checks issue #53: agents choose base prompt modules, which are
// assembled in a fixed order, and the static prefix is the same for every
// agent with the same modules (issue #51).
func TestModules(t *testing.T) {
	if got := NormalizeModules(" copperforge,bogus,core,core"); got != "core,copperforge" {
		t.Fatalf("NormalizeModules = %q", got)
	}
	core := SystemFor("core", "Be terse.", false)
	if strings.Contains(core, "## 10. Copperforge") || strings.Contains(core, "## 3. Default stack") {
		t.Fatal("unselected modules included")
	}
	if !strings.Contains(core, "## 4. Security requirements") || !strings.HasSuffix(core, "\n\nBe terse.") {
		t.Fatalf("core prompt wrong: %q", core[len(core)-200:])
	}
	if !strings.HasPrefix(core, CachePrefix("core", false)) || CachePrefix("core", true) != "" {
		t.Fatal("cache prefix is not the static start of the prompt")
	}
	if SystemFor("core", "  Be terse. ", true) != "Be terse." {
		t.Fatal("skipBase must return the extras alone")
	}
	app := Base("app")
	if strings.Index(app, "## 1. Hard constraints") < 0 || strings.Contains(app, "## 4. Security") {
		t.Fatal("app module wrong")
	}
	if !strings.HasPrefix(Base("app,core"), Base("core")[:200]) {
		t.Fatal("modules not assembled in the fixed order")
	}
	if Base("") != Base(AllModules) {
		t.Fatal("an empty selection must mean every module")
	}
	// Without known modules only the always-on parts remain: the node
	// deployment note (issue #126) and the additional requirements.
	if got := Base("bogus"); !strings.HasPrefix(got, "## D. Deploying to Copperforge nodes") || !strings.Contains(got, "\n\n## 11. Additional requirements") {
		t.Fatalf("no known modules: %q", got)
	}
	for _, m := range []string{"core", "app", "copperforge", "core,app,copperforge"} {
		if b := Base(m); strings.Count(b, "## D. Deploying") != 1 || strings.Index(b, "## D.") > strings.Index(b, "## 11.") {
			t.Fatalf("%s: runtime note missing or misplaced", m)
		}
	}
}
