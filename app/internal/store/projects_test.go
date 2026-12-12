package store

import (
	"context"
	"errors"
	"testing"
)

func TestProjectsCRUD(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateProject(ctx, Project{Name: "Web", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProject(ctx, Project{Name: "web"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate (case-insensitive) name: err = %v", err)
	}
	p, err := s.GetProject(ctx, id)
	if err != nil || p.Name != "Web" {
		t.Fatalf("get: %+v %v", p, err)
	}
	p.Context = "Go + SQLite"
	if err := s.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListProjects(ctx)
	if err != nil || len(list) != 1 || list[0].Context != "Go + SQLite" {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := s.DeleteProject(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetProject(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete err = %v", err)
	}
	if err := s.DeleteProject(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete err = %v", err)
	}
}
