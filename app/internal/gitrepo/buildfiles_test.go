package gitrepo

import (
	"context"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

func TestBuildFileKind(t *testing.T) {
	for path, want := range map[string]int{
		".github/workflows/ci.yml":         3,
		".gitea/workflows/test.yaml":       3,
		".gitlab-ci.yml":                   3,
		"sub/.gitlab-ci.yml":               0,
		".nvmrc":                           1,
		"web/.tool-versions":               1,
		"app/go.mod":                       2,
		"go.mod":                           0, // the root one is in Manifests
		"services/api/package.json":        2,
		"a/b/c/d/package.json":             0, // too deep
		"web/vite.config.ts":               4,
		"README.md":                        0,
		"app/internal/web/server.go":       0,
		".github/workflows/sub/deep/x.yml": 0,
	} {
		if got := buildFileKind(path); got != want {
			t.Errorf("buildFileKind(%q) = %d, want %d", path, got, want)
		}
	}
}

// TestReadSandboxMaterial checks issue #98: the autofill material adds
// toolchain pins, nested manifests and CI files (in that order) to what
// ReadDefault reads, and skips vendored directories.
func TestReadSandboxMaterial(t *testing.T) {
	ctx := context.Background()
	m := New(t.TempDir(), "Copperforge", "af@example.com")
	p := Project{ID: 1, Name: "Shop", DefaultBranch: "main"}
	res, err := m.CommitChanges(ctx, p, "agentflow/setup", "", []Change{
		{Path: "README.md", Content: []byte("# Shop\n")},
		{Path: "app/go.mod", Content: []byte("module shop\n\ngo 1.27\n")},
		{Path: ".github/workflows/ci.yml", Content: []byte("steps:\n  - run: cd app && go test ./...\n")},
		{Path: "web/.nvmrc", Content: []byte("22\n")},
		{Path: "web/node_modules/x/package.json", Content: []byte("{}")},
	}, "init")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := git.PlainOpen(m.Path(1))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(res.Commit))); err != nil {
		t.Fatal(err)
	}
	plain, err := m.ReadDefault(ctx, p)
	if err != nil || plain.Empty || plain.BuildFiles != "" {
		t.Fatalf("ReadDefault = %+v, %v", plain, err)
	}
	imp, err := m.ReadSandboxMaterial(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	b := imp.BuildFiles
	ci, nvm, mod := strings.Index(b, "## .github/workflows/ci.yml"), strings.Index(b, "## web/.nvmrc"), strings.Index(b, "## app/go.mod")
	if nvm < 0 || mod < nvm || ci < mod || !strings.Contains(b, "go 1.27") || strings.Contains(b, "node_modules") {
		t.Fatalf("build files:\n%s", b)
	}
	if !strings.Contains(strings.Join(imp.Tree, "\n"), "app/go.mod") {
		t.Fatalf("tree = %v", imp.Tree)
	}
}
