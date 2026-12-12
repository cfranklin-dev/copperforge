package store

import (
	"context"
	"strconv"
	"testing"
)

// TestImportWorkflowsIsAtomic covers issue #95: agents and workflows are
// created together, sub-workflow references are resolved to the new IDs,
// and a failure leaves nothing behind.
func TestImportWorkflowsIsAtomic(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	newAgent := Agent{Name: "Fresh", Model: "claude-haiku-5-5", Effort: "low", MaxTokens: 4000}
	wfs := []ImportedWorkflow{
		{Workflow: Workflow{Name: "Parent"}, Steps: []Step{{Name: "Fan", Kind: StepWorkflows}},
			StepAgents: []int64{0}, StepSubs: [][]int64{{-2}}},
		{Workflow: Workflow{Name: "Child", CostCapUSD: 2}, Steps: []Step{{Name: "A", Kind: StepAgent, PromptTemplate: "x"}, {Name: "B", Kind: StepAgent, PromptTemplate: "y"}},
			StepAgents: []int64{aid, -1}, StepSubs: [][]int64{nil, nil}, Variables: []Variable{{Name: "v", Default: "d"}}},
	}
	ids, err := s.ImportWorkflows(ctx, pid, []Agent{newAgent}, wfs)
	if err != nil || len(ids) != 2 {
		t.Fatalf("import: %v %v", ids, err)
	}
	parent, _ := s.ListSteps(ctx, ids[0])
	child, _ := s.ListSteps(ctx, ids[1])
	if parent[0].SubWorkflows != strconv.FormatInt(ids[1], 10) || child[0].AgentID != aid || child[1].AgentName != "Fresh" {
		t.Fatalf("parent %+v child %+v", parent, child)
	}
	if w, _ := s.GetWorkflow(ctx, ids[1]); w.CostCapUSD != 2 || w.WebhookEnabled || w.WebhookToken == "" {
		t.Fatalf("child workflow %+v", w)
	}
	if v, _ := s.ListVariables(ctx, ids[1]); len(v) != 1 || v[0].Name != "v" {
		t.Fatalf("variables %+v", v)
	}

	// The second workflow's name is taken: nothing of this import stays.
	agentsBefore, _ := s.ListAgents(ctx)
	wfsBefore, _ := s.ListWorkflows(ctx, pid)
	_, err = s.ImportWorkflows(ctx, pid, []Agent{{Name: "Another", Model: "claude-haiku-5-5", Effort: "low", MaxTokens: 4000}}, []ImportedWorkflow{
		{Workflow: Workflow{Name: "New one"}, Steps: []Step{{Name: "A", Kind: StepAgent, PromptTemplate: "x"}}, StepAgents: []int64{-1}, StepSubs: [][]int64{nil}},
		{Workflow: Workflow{Name: "Child"}, Steps: []Step{{Name: "A", Kind: StepAgent, PromptTemplate: "x"}}, StepAgents: []int64{aid}, StepSubs: [][]int64{nil}},
	})
	if err == nil {
		t.Fatal("conflicting import succeeded")
	}
	if a, _ := s.ListAgents(ctx); len(a) != len(agentsBefore) {
		t.Fatal("failed import left an agent")
	}
	if w, _ := s.ListWorkflows(ctx, pid); len(w) != len(wfsBefore) {
		t.Fatal("failed import left a workflow")
	}
}
