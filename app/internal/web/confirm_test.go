package web

import (
	"io/fs"
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestNoBrowserPopups keeps the browser's confirm, prompt and alert out of
// the UI (issue #171): hx-confirm is answered by js/confirm.js, and a text
// answer uses data-prompt instead of hx-prompt.
func TestNoBrowserPopups(t *testing.T) {
	native := regexp.MustCompile(`hx-prompt|\b(confirm|prompt|alert)\(`)
	err := fs.WalkDir(os.DirFS("."), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.Contains(path, "/vendor/") ||
			!(strings.HasSuffix(path, ".html") || strings.HasSuffix(path, ".js")) {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "//") {
				continue
			}
			if m := native.FindString(line); m != "" {
				t.Errorf("%s:%d uses %s: use hx-confirm or data-prompt", path, i+1, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	e := newTestEnv(t, withPassword)
	if !strings.Contains(e.authed().get("/").Body.String(), "js/confirm.js") {
		t.Error("the layout does not load js/confirm.js")
	}
}
