package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// TestInputsStyled checks issue #116: every <input> in the templates is
// either a type the stylesheet styles as a text field (including inputs
// without a type attribute) or one that is styled on purpose otherwise
// (checkbox, radio, hidden, file). A new input type must get a rule first.
func TestInputsStyled(t *testing.T) {
	css, err := embedded.ReadFile("static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	rule := string(css)
	if i := strings.Index(rule, "\ninput:not([type])"); i > 0 {
		rule = rule[i : i+strings.Index(rule[i:], "{")]
	}
	styled := map[string]bool{"checkbox": true, "radio": true, "hidden": true, "file": true}
	if strings.Contains(rule, "input:not([type])") {
		styled[""] = true
	}
	for _, m := range regexp.MustCompile(`input\[type=([a-z]+)\]`).FindAllStringSubmatch(rule, -1) {
		styled[m[1]] = true
	}
	input := regexp.MustCompile(`<input\b[^>]*>`)
	typ := regexp.MustCompile(`\stype="([a-z-]+)"`)
	err = fs.WalkDir(embedded, "templates", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := embedded.ReadFile(p)
		if err != nil {
			return err
		}
		for _, tag := range input.FindAllString(string(b), -1) {
			kind := ""
			if m := typ.FindStringSubmatch(tag); m != nil {
				kind = m[1]
			}
			if !styled[kind] {
				t.Errorf("%s: input type %q has no text-field rule in app.css: %s", p, kind, tag)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
