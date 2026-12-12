package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// TestStepResultPassedOn checks issue #57 (later steps receive only the final
// turn's text, while the step keeps its whole transcript) and issue #49
// (cache reads and writes are stored apart and added to the run).
func TestStepResultPassedOn(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "A", PromptTemplate: "first {{.Input}}"},
		{Name: "B", PromptTemplate: "got: {{step \"A\"}} / {{.Previous}}"},
	})
	h.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		if strings.HasPrefix(req.Prompt, "first") {
			return llm.Result{Text: "thinking aloud" + llm.ActivityLine("read main.go") + "final answer", FinalText: "final answer",
				ToolCalls: 1, StopReason: "end_turn", InputTokens: 10, CacheReadTokens: 900, CacheWriteTokens: 100, OutputTokens: 5}, nil
		}
		return llm.Result{Text: "done", StopReason: "end_turn", InputTokens: 1, CacheReadTokens: 2, OutputTokens: 3}, nil
	}
	h.start()
	id := h.enqueue("x")
	r := h.waitStatus(id, store.RunSucceeded)
	calls := h.fake.Calls()
	if calls[1].Prompt != "got: final answer / final answer" {
		t.Fatalf("second prompt %q", calls[1].Prompt)
	}
	steps := h.steps(id)
	if !strings.Contains(steps[0].Output, "[tool] read main.go") || steps[0].Result != "final answer" || steps[0].Passed() != "final answer" {
		t.Fatalf("step A output %q result %q", steps[0].Output, steps[0].Result)
	}
	if steps[1].Result != "" || steps[1].Passed() != "done" {
		t.Fatalf("a step without tool calls passes its output: %q", steps[1].Result)
	}
	if steps[0].CacheReadTokens != 900 || steps[0].CacheWriteTokens != 100 || steps[0].InputTokens != 10 {
		t.Fatalf("step tokens %+v", steps[0])
	}
	if r.InputTokens != 11 || r.CacheReadTokens != 902 || r.CacheWriteTokens != 100 || r.OutputTokens != 8 || r.TotalInput() != 1013 {
		t.Fatalf("run tokens in %d read %d write %d out %d", r.InputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.OutputTokens)
	}
}

// TestBatchStep checks issue #61: a batch step without tools is sent as a
// batch, its batch ID is saved while it runs, and a resumed step polls the
// saved batch instead of submitting a new one.
func TestBatchStep(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "A", PromptTemplate: "do {{.Input}}", Batch: true}})
	var mu sync.Mutex
	var seen []llm.Request
	var savedDuringCall string
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		mu.Lock()
		seen = append(seen, req)
		mu.Unlock()
		if req.BatchID == "" && req.OnBatch != nil {
			req.OnBatch("msgbatch_1")
		}
		steps, _ := h.store.ListRunSteps(context.WithoutCancel(ctx), firstRun(h))
		if len(steps) > 0 {
			mu.Lock()
			savedDuringCall = steps[0].BatchID
			mu.Unlock()
		}
		return llm.Result{Text: "batched", StopReason: "end_turn"}, nil
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)
	mu.Lock()
	if len(seen) != 1 || !seen[0].Batch || seen[0].KeepBatch == nil || !seen[0].KeepBatch() || savedDuringCall != "msgbatch_1" {
		t.Fatalf("batch request %+v, saved %q", seen, savedDuringCall)
	}
	mu.Unlock()

	// A step interrupted while its batch ran resumes the saved batch.
	id2, _ := h.store.CreateRun(context.Background(), h.wfID, "manual", "y")
	st := h.steps(id2)[0]
	if err := h.store.SetRunStepBatch(context.Background(), st.ID, "msgbatch_9"); err != nil {
		t.Fatal(err)
	}
	h.engine.Notify()
	h.waitStatus(id2, store.RunSucceeded)
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[1].BatchID != "msgbatch_9" {
		t.Fatalf("resumed request %+v", seen[len(seen)-1])
	}
	// Steps with repository tools never batch: they need a tool loop.
	req := StepRequest(store.RunStep{Batch: true, RepoAccess: store.RepoRead}, llm.Model{ID: "m"}, "x", prompt.Project{}, nil, nil, nil, false, 0)
	if req.Batch {
		t.Fatal("a tool step was batched")
	}
}

// firstRun returns the oldest run's ID.
func firstRun(h *harness) int64 {
	runs, _ := h.store.ListRuns(context.Background(), store.RunFilter{})
	if len(runs) == 0 {
		return 0
	}
	return runs[len(runs)-1].ID
}

// subHarness builds a parent workflow whose "Fan" step runs the given child
// workflows, followed by a "Sum" step, on a single worker.
func subHarness(t *testing.T, children map[string][]store.Step) (*harness, map[string]int64) {
	t.Helper()
	h := newHarness(t, []store.Step{{Name: "Seed", PromptTemplate: "seed"}})
	ctx := context.Background()
	wf, _ := h.store.GetWorkflow(ctx, h.wfID)
	agentID := h.steps0(ctx)[0].AgentID
	ids := map[string]int64{}
	var list []string
	for _, name := range []string{"Alpha", "Beta", "Gamma"} {
		steps, ok := children[name]
		if !ok {
			continue
		}
		for i := range steps {
			if !steps[i].NoModel() {
				steps[i].AgentID = agentID
			}
		}
		id, err := h.store.CreateWorkflow(ctx, store.Workflow{ProjectID: wf.ProjectID, Name: name}, steps)
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
		list = append(list, fmt.Sprint(id))
	}
	parent, err := h.store.CreateWorkflow(ctx, store.Workflow{ProjectID: wf.ProjectID, Name: "Parent"}, []store.Step{
		{Name: "Fan", Kind: store.StepWorkflows, SubWorkflows: strings.Join(list, ","), PromptTemplate: "part of {{.Input}}"},
		{Name: "Sum", AgentID: agentID, PromptTemplate: "sum:\n{{step \"Fan\"}}"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.wfID = parent
	// One worker: a parent waiting on its children must not deadlock.
	h.engine = New(h.store, h.fake, NewBroker(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{Workers: 1, PollInterval: 20 * time.Millisecond, SaveInterval: time.Millisecond, Recorder: h.rec})
	return h, ids
}

func (h *harness) steps0(ctx context.Context) []store.Step {
	s, err := h.store.ListSteps(ctx, h.wfID)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// TestSubWorkflows checks issue #48: a workflows step runs the listed
// workflows in parallel as child runs (which the one-run-per-project rule
// does not block, even on one worker), and later steps get their results.
func TestSubWorkflows(t *testing.T) {
	h, ids := subHarness(t, map[string][]store.Step{
		"Alpha": {{Name: "A1", PromptTemplate: "alpha {{.Input}}"}},
		"Beta":  {{Name: "B1", PromptTemplate: "beta {{.Input}}"}, {Name: "B2", PromptTemplate: "beta two {{.Previous}}"}},
	})
	h.start()
	id := h.enqueue("the job")
	h.waitStatus(id, store.RunSucceeded)
	steps := h.steps(id)
	fan := steps[0]
	if fan.Status != store.StepSucceeded || !strings.Contains(fan.Output, "## Alpha (run #") || !strings.Contains(fan.Output, "output for: alpha part of the job") ||
		!strings.Contains(fan.Output, "## Beta (run #") || !strings.Contains(fan.Output, "output for: beta two output for: beta part of the job") {
		t.Fatalf("fan output %q", fan.Output)
	}
	if !strings.Contains(steps[1].Prompt, "## Alpha") || !strings.Contains(steps[1].Prompt, "## Beta") {
		t.Fatalf("sum prompt %q", steps[1].Prompt)
	}
	children, _ := h.store.ListChildRuns(context.Background(), id, fan.ID)
	if len(children) != 2 {
		t.Fatalf("children %+v", children)
	}
	for _, c := range children {
		if c.ParentRunID != id || c.ParentStepID != fan.ID || c.Status != store.RunSucceeded || c.Trigger != "workflow" || c.Input != "part of the job" {
			t.Fatalf("child %+v", c)
		}
		if c.WorkflowID != ids["Alpha"] && c.WorkflowID != ids["Beta"] {
			t.Fatalf("child of workflow %d", c.WorkflowID)
		}
	}
	if err := h.engine.Retry(context.Background(), children[0].ID); err == nil {
		t.Fatal("a child run was retried on its own")
	}
}

// TestSubWorkflowsRetryReusesSucceeded checks that rerunning a workflows
// step (after a failure, as after a restart) reuses children that succeeded.
func TestSubWorkflowsRetryReusesSucceeded(t *testing.T) {
	h, _ := subHarness(t, map[string][]store.Step{
		"Alpha": {{Name: "A1", PromptTemplate: "alpha {{.Input}}"}},
		"Beta":  {{Name: "B1", PromptTemplate: "beta {{.Input}}"}},
	})
	var mu sync.Mutex
	failBeta := true
	h.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(req.Prompt, "beta") && failBeta {
			failBeta = false
			return llm.Result{}, errors.New("boom")
		}
		first, _, _ := strings.Cut(req.Prompt, "\n")
		return llm.Result{Text: "ok " + first, StopReason: "end_turn"}, nil
	}
	h.start()
	id := h.enqueue("job")
	r := h.waitStatus(id, store.RunFailed)
	if !strings.Contains(r.Error, "sub-workflows failed") || !strings.Contains(r.Error, "Beta") {
		t.Fatalf("error %q", r.Error)
	}
	if err := h.engine.Retry(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)
	alpha := 0
	for _, c := range h.fake.Calls() {
		if strings.HasPrefix(c.Prompt, "alpha") {
			alpha++
		}
	}
	if alpha != 1 {
		t.Fatalf("Alpha ran %d times; a succeeded child must be reused", alpha)
	}
}

// TestSubWorkflowLimits checks that children cannot wait for approval or
// start sub-workflows themselves (no recursion), and that a workflow cannot
// list itself.
func TestSubWorkflowLimits(t *testing.T) {
	h, _ := subHarness(t, map[string][]store.Step{
		"Alpha": {{Name: "A1", PromptTemplate: "alpha", RequiresApproval: true}},
	})
	h.start()
	id := h.enqueue("job")
	r := h.waitStatus(id, store.RunFailed)
	if !strings.Contains(r.Error, "requires approval") {
		t.Fatalf("approval child: %q", r.Error)
	}

	h2, ids := subHarness(t, map[string][]store.Step{"Alpha": {{Name: "A1", PromptTemplate: "alpha"}}})
	ctx := context.Background()
	// Beta runs sub-workflows itself: it cannot be a child.
	wf, _ := h2.store.GetWorkflow(ctx, h2.wfID)
	beta, err := h2.store.CreateWorkflow(ctx, store.Workflow{ProjectID: wf.ProjectID, Name: "Beta"}, []store.Step{
		{Name: "Nested", Kind: store.StepWorkflows, SubWorkflows: fmt.Sprint(ids["Alpha"])},
	})
	if err != nil {
		t.Fatal(err)
	}
	fan := h2.steps0(ctx)[0]
	fan.SubWorkflows = fmt.Sprint(beta)
	if err := h2.store.UpdateStep(ctx, fan); err != nil {
		t.Fatal(err)
	}
	h2.start()
	id = h2.enqueue("job")
	if r := h2.waitStatus(id, store.RunFailed); !strings.Contains(r.Error, "runs sub-workflows itself") {
		t.Fatalf("nested child: %q", r.Error)
	}
	fan.SubWorkflows = fmt.Sprint(h2.wfID)
	if err := h2.store.UpdateStep(ctx, fan); err != nil {
		t.Fatal(err)
	}
	id = h2.enqueue("job")
	if r := h2.waitStatus(id, store.RunFailed); !strings.Contains(r.Error, "cannot run itself") {
		t.Fatalf("self reference: %q", r.Error)
	}
}

// TestRequeueCancelsInterruptedChildren checks the restart path of issue
// #48: interrupted child runs are canceled (their parent step starts them
// again) while the parent is requeued.
func TestRequeueCancelsInterruptedChildren(t *testing.T) {
	h, ids := subHarness(t, map[string][]store.Step{"Alpha": {{Name: "A1", PromptTemplate: "alpha"}}})
	ctx := context.Background()
	parent, _ := h.store.CreateRun(ctx, h.wfID, "manual", "job")
	if _, ok, _ := h.store.ClaimNextRun(ctx); !ok {
		t.Fatal("parent not claimed")
	}
	fan := h.steps(parent)[0]
	child, err := h.store.CreateChildRun(ctx, ids["Alpha"], parent, fan.ID, "job")
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := h.store.GetRun(ctx, child); r.Status != store.RunRunning {
		t.Fatalf("child starts %q", r.Status)
	}
	if _, ok, _ := h.store.ClaimNextRun(ctx); ok {
		t.Fatal("a worker could claim something while the parent runs")
	}
	if n, err := h.store.RequeueInterrupted(ctx); err != nil || n != 1 {
		t.Fatalf("requeued %d, %v", n, err)
	}
	if r, _ := h.store.GetRun(ctx, child); r.Status != store.RunCanceled {
		t.Fatalf("child after restart %q", r.Status)
	}
	if r, _ := h.store.GetRun(ctx, parent); r.Status != store.RunQueued {
		t.Fatalf("parent after restart %q", r.Status)
	}
	// Workflows from another project are refused.
	other, _ := h.store.CreateProject(ctx, store.Project{Name: "Other", DefaultBranch: "main"})
	owf, _ := h.store.CreateWorkflow(ctx, store.Workflow{ProjectID: other, Name: "X"}, []store.Step{{Name: "S", Kind: store.StepCommit}})
	if _, err := h.store.CreateChildRun(ctx, owf, parent, fan.ID, "job"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cross-project child: %v", err)
	}
}
