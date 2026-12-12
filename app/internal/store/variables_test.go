package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestResolveVariables(t *testing.T) {
	defs := []Variable{{Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}, {Name: "note", Default: ""}}
	got, err := ResolveVariables(defs, map[string]string{"note": "hi"})
	if err != nil || got["mode"] != "quick" || got["note"] != "hi" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []map[string]string{
		{"mode": "slow"},
		{"nope": "x"},
		{"note": strings.Repeat("x", MaxVariableValue+1)},
	} {
		if _, err := ResolveVariables(defs, bad); !errors.Is(err, ErrInvalidVariable) {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
}

func TestVariableCRUDAndRunSnapshot(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid, aid := fixture(t, s)
	wfID, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "S", AgentID: aid, PromptTemplate: "x", Condition: `eq .Vars.mode "full"`}})
	if err != nil {
		t.Fatal(err)
	}
	if steps, _ := s.ListSteps(ctx, wfID); steps[0].Condition != `eq .Vars.mode "full"` {
		t.Fatalf("condition not stored: %+v", steps[0])
	}
	id, err := s.CreateVariable(ctx, Variable{WorkflowID: wfID, Name: "mode", Default: "quick", Description: "d", Choices: []string{"quick", "full"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateVariable(ctx, Variable{WorkflowID: wfID, Name: "mode"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate name: %v", err)
	}
	v, err := s.GetVariable(ctx, wfID, id)
	if err != nil || v.Default != "quick" || len(v.Choices) != 2 || v.Choices[1] != "full" {
		t.Fatalf("get: %+v %v", v, err)
	}
	if _, err := s.CreateRunWithVars(ctx, wfID, "manual", "", map[string]string{"mode": "slow"}); !errors.Is(err, ErrInvalidVariable) {
		t.Fatalf("invalid choice: %v", err)
	}
	runID, err := s.CreateRunWithVars(ctx, wfID, "manual", "", map[string]string{"mode": "full"})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := s.GetRun(ctx, runID)
	if r.Variables["mode"] != "full" {
		t.Fatalf("variables = %v", r.Variables)
	}
	rs, _ := s.ListRunSteps(ctx, runID)
	if rs[0].Condition != `eq .Vars.mode "full"` {
		t.Fatalf("condition not snapshotted: %+v", rs[0])
	}
	if err := s.DeleteVariable(ctx, wfID, id); err != nil {
		t.Fatal(err)
	}
	if vs, _ := s.ListVariables(ctx, wfID); len(vs) != 0 {
		t.Fatalf("still listed: %v", vs)
	}
	if r, _ := s.GetRun(ctx, runID); r.Variables["mode"] != "full" {
		t.Fatal("deleting the variable changed an existing run")
	}
}
