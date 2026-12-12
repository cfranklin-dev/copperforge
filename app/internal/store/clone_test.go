package store

import (
	"context"
	"strings"
	"testing"
)

func TestCloneAgent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	id, err := s.CreateAgent(ctx, Agent{Name: "Coder", Role: "r", Model: "claude-opus-5-5", Effort: "max", MaxTokens: 4000,
		SystemPrompt: "sp", ChatEnabled: true, SkipBasePrompt: true})
	if err != nil {
		t.Fatal(err)
	}
	c1, err := s.CloneAgent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.CloneAgent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	a1, _ := s.GetAgent(ctx, c1)
	a2, _ := s.GetAgent(ctx, c2)
	if a1.Name != "Coder (copy)" || a2.Name != "Coder (copy 2)" {
		t.Fatalf("names %q %q", a1.Name, a2.Name)
	}
	if a1.Role != "r" || a1.Effort != "max" || a1.MaxTokens != 4000 || a1.SystemPrompt != "sp" || !a1.ChatEnabled || !a1.SkipBasePrompt {
		t.Fatalf("clone fields: %+v", a1)
	}
	long, _ := s.CreateAgent(ctx, Agent{Name: strings.Repeat("x", 100), Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	cl, err := s.CloneAgent(ctx, long)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := s.GetAgent(ctx, cl); len([]rune(a.Name)) != 100 || !strings.HasSuffix(a.Name, " (copy)") {
		t.Fatalf("long name %q", a.Name)
	}
	if _, err := s.CloneAgent(ctx, 9999); err != ErrNotFound {
		t.Fatalf("missing: %v", err)
	}
}

func TestCloneWorkflow(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid, aid := fixture(t, s)
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Build", Description: "d"}, []Step{
		{Name: "Plan", AgentID: aid, PromptTemplate: "{{.Input}}", RequiresApproval: true, Condition: `eq .Vars.x "y"`, RepoAccess: RepoRead},
		{Name: "Commit", Kind: StepCommit},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVariable(ctx, Variable{WorkflowID: wid, Name: "x", Default: "y", Choices: []string{"y", "n"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetWebhookEnabled(ctx, wid, true); err != nil {
		t.Fatal(err)
	}
	cid, err := s.CloneWorkflow(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	orig, _ := s.GetWorkflow(ctx, wid)
	c, _ := s.GetWorkflow(ctx, cid)
	if c.Name != "Build (copy)" || c.ProjectID != pid || c.Description != "d" || c.WebhookEnabled || c.WebhookToken == orig.WebhookToken {
		t.Fatalf("clone: %+v", c)
	}
	steps, _ := s.ListSteps(ctx, cid)
	if len(steps) != 2 || steps[0].Name != "Plan" || steps[0].AgentID != aid || !steps[0].RequiresApproval ||
		steps[0].Condition != `eq .Vars.x "y"` || steps[0].RepoAccess != RepoRead || !steps[1].IsCommit() || steps[1].Position != 2 {
		t.Fatalf("steps: %+v", steps)
	}
	vars, _ := s.ListVariables(ctx, cid)
	if len(vars) != 1 || vars[0].Name != "x" || len(vars[0].Choices) != 2 {
		t.Fatalf("vars: %+v", vars)
	}
	if got := stepNames(t, s, wid); len(got) != 2 {
		t.Fatalf("original changed: %v", got)
	}
}
