package gitrepo

import (
	"context"
	"errors"
	"testing"
)

func TestEnvExamples(t *testing.T) {
	m := New(t.TempDir(), "", "")
	p := Project{ID: 1, DefaultBranch: "main"}
	if got, err := m.EnvExamples(1, "main", false); err != nil || len(got) != 0 {
		t.Fatalf("no repository: %v %v", got, err)
	}
	var files []Change
	for _, name := range []string{"api/.env.example", ".env.example", ".env", "node_modules/x/.env.example", "a/b/c/d/.env.example", "web/app/.env.sample"} {
		files = append(files, Change{Path: name, Content: []byte("A=" + name + "\n")})
	}
	if _, err := m.CommitDefault(context.Background(), p, files, "files"); err != nil {
		t.Fatal(err)
	}
	got, err := m.EnvExamples(1, "main", false)
	if err != nil || len(got) != 3 || got[0].Path != ".env.example" || got[1].Path != "api/.env.example" || got[2].Path != "web/app/.env.sample" ||
		string(got[1].Content) != "A=api/.env.example\n" {
		t.Fatalf("%v %+v", err, got)
	}
	defer m.lock(1)()
	if _, err := m.EnvExamples(1, "main", false); !errors.Is(err, ErrBusy) {
		t.Fatalf("held: %v", err)
	}
}
