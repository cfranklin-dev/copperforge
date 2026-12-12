package copperforge

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"testing"
)

// TestAgentSourceSelfContained checks that every copperforge package the
// embedded agent source imports is embedded too, so the on-demand agent
// build (issue #126) cannot fail on a missing package.
func TestAgentSourceSelfContained(t *testing.T) {
	dirs := map[string]bool{}
	var files []string
	err := fs.WalkDir(AgentSource, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			files = append(files, p)
			dirs[path.Dir(p)] = true
		}
		return err
	})
	if err != nil || len(files) == 0 {
		t.Fatalf("walk: %v (%d files)", err, len(files))
	}
	for _, f := range files {
		src, _ := fs.ReadFile(AgentSource, f)
		af, err := parser.ParseFile(token.NewFileSet(), f, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if rel, ok := strings.CutPrefix(p, "copperforge/"); ok && !dirs[rel] {
				t.Errorf("%s imports %s, which is not embedded in AgentSource", f, p)
			}
		}
	}
}
