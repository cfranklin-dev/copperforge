package store

import (
	"context"
	"testing"
)

// TestSeedProjectOnceNameTaken checks that seeding leaves an existing
// project with the same name alone and still records the flag (issue #70).
func TestSeedProjectOnceNameTaken(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.CreateProject(ctx, Project{Name: "hello world", DefaultBranch: "main", Description: "mine"}); err != nil {
		t.Fatal(err)
	}
	ok, err := s.SeedProjectOnce(ctx, "seeded_x", Project{Name: "Hello World", DefaultBranch: "main"}, Workflow{Name: "W"},
		[]Step{{Name: "Write", AgentName: "Nobody", PromptTemplate: "x"}})
	if ok || err != nil {
		t.Fatalf("seeded over an existing project: %v %v", ok, err)
	}
	if _, set, _ := s.GetSetting(ctx, "seeded_x"); !set {
		t.Fatal("flag not recorded")
	}
	projects, _ := s.ListProjects(ctx)
	if len(projects) != 1 || projects[0].Description != "mine" || projects[0].WorkflowCount != 0 {
		t.Fatalf("projects %+v", projects)
	}
}
