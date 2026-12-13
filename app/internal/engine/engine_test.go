package engine

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/db"
	"copperforge/internal/llm"
	"copperforge/internal/llm/llmtest"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

type harness struct {
	t      *testing.T
	store  *store.Store
	fake   *llmtest.Fake
	engine *Engine
	rec    *fakeRecorder
	wfID   int64
	cancel context.CancelFunc
}

// fakeRecorder notes which runs were handed to the recorder.
type fakeRecorder struct {
	mu   sync.Mutex
	runs []int64
}

func (f *fakeRecorder) RecordRun(_ context.Context, id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, id)
}

func (f *fakeRecorder) recorded() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.runs...)
}

func newHarness(t *testing.T, steps []store.Step) *harness {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	ctx := context.Background()
	pid, _ := st.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "Go service"})
	aid, _ := st.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 2000, SystemPrompt: "sys"})
	for i := range steps {
		steps[i].AgentID = aid
	}
	wfID, err := st.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Flow"}, steps)
	if err != nil {
		t.Fatal(err)
	}
	fake := &llmtest.Fake{}
	rec := &fakeRecorder{}
	eng := New(st, fake, NewBroker(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		Options{Workers: 2, PollInterval: 20 * time.Millisecond, SaveInterval: time.Millisecond, Recorder: rec})
	return &harness{t: t, store: st, fake: fake, engine: eng, rec: rec, wfID: wfID}
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	if err := h.engine.Start(ctx); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { cancel(); h.engine.Wait() })
}

func (h *harness) enqueue(input string) int64 {
	id, err := h.store.CreateRun(context.Background(), h.wfID, "manual", input)
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine.Notify()
	return id
}

func (h *harness) waitStatus(runID int64, want ...string) store.Run {
	h.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		r, err := h.store.GetRun(context.Background(), runID)
		if err != nil {
			h.t.Fatal(err)
		}
		for _, w := range want {
			if r.Status == w {
				return r
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := h.store.GetRun(context.Background(), runID)
	h.t.Fatalf("run %d status %q, want %v (error %q)", runID, r.Status, want, r.Error)
	return r
}

func (h *harness) steps(runID int64) []store.RunStep {
	s, err := h.store.ListRunSteps(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return s
}

// TestProjectContextNotDuplicated checks that a template that already puts
// the project context in the prompt does not get it in the system prompt too.
func TestProjectContextNotDuplicated(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Plan", PromptTemplate: "Context: {{.Project.Context}}\nTask: {{.Input}}"}})
	h.start()
	h.waitStatus(h.enqueue("x"), store.RunSucceeded)
	c := h.fake.Calls()[0]
	if c.System != prompt.WithBase("sys")+"\n\n"+prompt.MadeInNote || !strings.Contains(c.Prompt, "Go service") {
		t.Fatalf("system = %q, prompt = %q", c.System, c.Prompt)
	}
}

// TestMadeInFooter checks the "Made in Copperforge" instruction (issue
// #189): on by default, gone once the project turns it off.
func TestMadeInFooter(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Plan", PromptTemplate: "{{.Input}}"}})
	h.start()
	h.waitStatus(h.enqueue("x"), store.RunSucceeded)
	if c := h.fake.Calls()[0]; !strings.HasSuffix(c.System, "</project_context>\n\n"+prompt.MadeInNote) {
		t.Fatalf("default: %q", c.System)
	}
	wf, err := h.store.GetWorkflow(context.Background(), h.wfID)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetProjectMadeIn(context.Background(), wf.ProjectID, false); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(h.enqueue("y"), store.RunSucceeded)
	if c := h.fake.Calls()[1]; strings.Contains(c.System, "made_in_footer") || !strings.HasSuffix(c.System, "</project_context>") {
		t.Fatalf("off: %q", c.System)
	}
}

func twoSteps() []store.Step {
	return []store.Step{
		{Name: "Plan", PromptTemplate: "Plan for {{.Project.Name}}: {{.Input}}"},
		{Name: "Build", PromptTemplate: "Build using {{step \"Plan\"}} / prev={{.Previous}}"},
	}
}

func TestRunSucceedsAndChainsOutputs(t *testing.T) {
	h := newHarness(t, twoSteps())
	h.start()
	id := h.enqueue("add search")
	r := h.waitStatus(id, store.RunSucceeded)

	calls := h.fake.Calls()
	if len(calls) != 2 {
		t.Fatalf("calls = %d", len(calls))
	}
	if calls[0].Prompt != "Plan for Shop: add search" || !strings.HasPrefix(calls[0].System, prompt.WithBase("sys")+"\n\n") || calls[0].Effort != "high" || calls[0].Model.ID != "claude-opus-5-5" {
		t.Fatalf("first request: %+v", calls[0])
	}
	// Every step carries the project context in its system prompt (issue #18).
	for i, c := range calls {
		if !strings.Contains(c.System, "<project_context>\nGo service\n</project_context>") || !strings.Contains(c.System, `project "Shop"`) {
			t.Fatalf("call %d system lacks the project context: %q", i, c.System)
		}
	}
	want := "Build using output for: Plan for Shop: add search / prev=output for: Plan for Shop: add search"
	if calls[1].Prompt != want {
		t.Fatalf("second prompt = %q", calls[1].Prompt)
	}
	if r.InputTokens != 20 || r.OutputTokens != 10 || r.FinishedAt == nil {
		t.Fatalf("run totals: %+v", r)
	}
	for _, st := range h.steps(id) {
		if st.Status != store.StepSucceeded || st.Output == "" || st.Prompt == "" {
			t.Fatalf("step %+v", st)
		}
	}
}

func TestStepFailureSkipsRemaining(t *testing.T) {
	h := newHarness(t, twoSteps())
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{}, errors.New("upstream exploded")
	}
	h.start()
	id := h.enqueue("x")
	r := h.waitStatus(id, store.RunFailed)
	if !strings.Contains(r.Error, "upstream exploded") || !strings.Contains(r.Error, `"Plan"`) {
		t.Fatalf("error = %q", r.Error)
	}
	s := h.steps(id)
	if s[0].Status != store.StepFailed || s[1].Status != store.StepSkipped {
		t.Fatalf("statuses %s %s", s[0].Status, s[1].Status)
	}
}

func TestRefusalAndTruncationFail(t *testing.T) {
	for stop, want := range map[string]string{"refusal": "declined", "max_tokens": "max output tokens"} {
		h := newHarness(t, twoSteps())
		h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
			return llm.Result{Text: "partial", StopReason: stop, RefusalCategory: "cyber"}, nil
		}
		h.start()
		id := h.enqueue("x")
		r := h.waitStatus(id, store.RunFailed)
		if !strings.Contains(r.Error, want) {
			t.Errorf("%s: error = %q", stop, r.Error)
		}
		if s := h.steps(id); s[0].Output != "partial" {
			t.Errorf("%s: partial output not kept", stop)
		}
	}
}

func TestBadTemplateFailsStep(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Only", PromptTemplate: "{{.Missing}}"}})
	h.start()
	r := h.waitStatus(h.enqueue("x"), store.RunFailed)
	if !strings.Contains(r.Error, "prompt template") {
		t.Fatalf("error = %q", r.Error)
	}
	if len(h.fake.Calls()) != 0 {
		t.Fatal("API called despite template error")
	}
}

func TestCancelAbortsInFlightRequest(t *testing.T) {
	h := newHarness(t, twoSteps())
	started := make(chan struct{})
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		close(started)
		<-ctx.Done()
		return llm.Result{}, ctx.Err()
	}
	h.start()
	id := h.enqueue("x")
	<-started
	if ok, err := h.engine.Cancel(context.Background(), id); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	h.waitStatus(id, store.RunCanceled)
	s := h.steps(id)
	if s[0].Status != store.StepCanceled || s[1].Status != store.StepCanceled {
		t.Fatalf("statuses %s %s", s[0].Status, s[1].Status)
	}
}

func TestCancelQueuedRun(t *testing.T) {
	h := newHarness(t, twoSteps()) // engine not started: run stays queued
	id := h.enqueue("x")
	if ok, err := h.engine.Cancel(context.Background(), id); err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	r, _ := h.store.GetRun(context.Background(), id)
	if r.Status != store.RunCanceled {
		t.Fatalf("status %q", r.Status)
	}
}

func TestResumeAfterRestart(t *testing.T) {
	h := newHarness(t, twoSteps())
	ctx := context.Background()
	id := h.enqueue("x")
	// Simulate a previous process that finished step 1 and died during step 2.
	if _, _, err := h.store.ClaimNextRun(ctx); err != nil {
		t.Fatal(err)
	}
	s := h.steps(id)
	_ = h.store.StartRunStep(ctx, s[0].ID, "p")
	_ = h.store.FinishRunStep(ctx, id, s[0].ID, store.StepResult{Status: store.StepSucceeded, Output: "the plan"})
	_ = h.store.StartRunStep(ctx, s[1].ID, "p2")

	h.start()
	h.waitStatus(id, store.RunSucceeded)
	calls := h.fake.Calls()
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "the plan") {
		t.Fatalf("resume should only run step 2 with step 1's output: %+v", calls)
	}
}

func TestShutdownLeavesRunResumable(t *testing.T) {
	h := newHarness(t, twoSteps())
	started := make(chan struct{})
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		close(started)
		<-ctx.Done()
		return llm.Result{}, ctx.Err()
	}
	h.start()
	id := h.enqueue("x")
	<-started
	h.cancel()
	h.engine.Wait()
	r, _ := h.store.GetRun(context.Background(), id)
	if r.Status != store.RunRunning {
		t.Fatalf("status after shutdown = %q, want running (to be requeued)", r.Status)
	}
}

func TestBrokerStreamsDeltas(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Only", PromptTemplate: "{{.Input}}"}})
	id := h.enqueue("hello there")
	sub := h.engine.Broker().Subscribe(id)
	defer sub.Close()
	events := sub.C
	h.start()
	var text strings.Builder
	timeout := time.After(30 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == EventDelta {
				text.WriteString(ev.Text)
			}
			if ev.Type == EventDone {
				if text.String() != "output for: hello there" {
					t.Fatalf("streamed %q", text.String())
				}
				return
			}
		case <-timeout:
			t.Fatal("timed out waiting for done event")
		}
	}
}

func TestRecorderCalledOnceRunEnds(t *testing.T) {
	h := newHarness(t, twoSteps())
	h.start()
	ok := h.enqueue("x")
	h.waitStatus(ok, store.RunSucceeded)
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{}, errors.New("boom")
	}
	bad := h.enqueue("y")
	h.waitStatus(bad, store.RunFailed)
	deadline := time.Now().Add(30 * time.Second)
	for len(h.rec.recorded()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := h.rec.recorded(); len(got) != 2 || got[0] != ok || got[1] != bad {
		t.Fatalf("recorded %v, want [%d %d]", got, ok, bad)
	}
}

func TestVariablesAndConditionalSteps(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Plan", PromptTemplate: "Plan {{.Input}} in {{.Vars.mode}} mode"},
		{Name: "Review", PromptTemplate: "Review {{step \"Plan\"}}", Condition: `eq .Vars.mode "full"`},
		{Name: "Ship", PromptTemplate: "Ship [{{step \"Review\"}}] prev={{.Previous}}"},
	})
	ctx := context.Background()
	if _, err := h.store.CreateVariable(ctx, store.Variable{WorkflowID: h.wfID, Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}); err != nil {
		t.Fatal(err)
	}
	h.start()

	// Default value: Review is skipped, Ship sees "" for it and Plan as previous.
	id := h.enqueue("search")
	h.waitStatus(id, store.RunSucceeded)
	s := h.steps(id)
	if s[1].Status != store.StepSkipped || !strings.Contains(s[1].SkipReason, "condition was false") || s[1].Error != "" {
		t.Fatalf("review step: %+v", s[1])
	}
	calls := h.fake.Calls()
	if len(calls) != 2 || calls[0].Prompt != "Plan search in quick mode" {
		t.Fatalf("calls: %+v", calls)
	}
	if want := "Ship [] prev=output for: Plan search in quick mode"; calls[1].Prompt != want {
		t.Fatalf("ship prompt = %q", calls[1].Prompt)
	}

	// Overridden value: all three steps run.
	id2, err := h.store.CreateRunWithVars(ctx, h.wfID, "manual", "search", map[string]string{"mode": "full"})
	if err != nil {
		t.Fatal(err)
	}
	h.engine.Notify()
	r := h.waitStatus(id2, store.RunSucceeded)
	if r.Variables["mode"] != "full" {
		t.Fatalf("snapshot = %v", r.Variables)
	}
	for _, st := range h.steps(id2) {
		if st.Status != store.StepSucceeded {
			t.Fatalf("step %s: %s", st.Name, st.Status)
		}
	}
	if n := len(h.fake.Calls()); n != 5 {
		t.Fatalf("calls = %d, want 5", n)
	}

	// Later edits to the variable do not change the snapshot.
	vars, _ := h.store.ListVariables(ctx, h.wfID)
	vars[0].Default = "full"
	if err := h.store.UpdateVariable(ctx, vars[0]); err != nil {
		t.Fatal(err)
	}
	if r, _ := h.store.GetRun(ctx, id); r.Variables["mode"] != "quick" {
		t.Fatalf("snapshot changed: %v", r.Variables)
	}
}

func TestConditionErrorFailsStep(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Only", PromptTemplate: "x", Condition: `eq .Vars.gone "x"`}})
	h.start()
	r := h.waitStatus(h.enqueue("x"), store.RunFailed)
	if !strings.Contains(r.Error, "condition") {
		t.Fatalf("error = %q", r.Error)
	}
	if len(h.fake.Calls()) != 0 {
		t.Fatal("API called despite condition error")
	}
}

func TestSkippedStepDoesNotAskForApproval(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Plan", PromptTemplate: "plan"},
		{Name: "Deploy", PromptTemplate: "deploy", RequiresApproval: true, Condition: `contains (step "Plan") "DEPLOY"`},
	})
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)
	if s := h.steps(id); s[1].Status != store.StepSkipped {
		t.Fatalf("deploy status %s", s[1].Status)
	}
}

// TestOneRunPerProject checks that a second run of the same project waits
// until the first one has finished, even with idle workers (issue #21).
func TestOneRunPerProject(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Plan", PromptTemplate: "{{.Input}}"}})
	release := make(chan struct{})
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.Prompt == "first" {
			select {
			case <-release:
			case <-ctx.Done():
				return llm.Result{}, ctx.Err()
			}
		}
		return llm.Result{Text: "ok", StopReason: "end_turn"}, nil
	}
	h.start()
	first := h.enqueue("first")
	h.waitStatus(first, store.RunRunning)
	second := h.enqueue("second")
	time.Sleep(100 * time.Millisecond) // several poll intervals with a free worker
	if r := h.waitStatus(second, store.RunQueued); r.StartedAt != nil {
		t.Fatalf("second run started while the first was running")
	}
	close(release)
	h.waitStatus(first, store.RunSucceeded)
	h.waitStatus(second, store.RunSucceeded)
}

// TestSkipBasePrompt checks that an agent that opted out of the base prompt
// (issue #44) sends its own system prompt, still followed by the project
// context, and that runs keep the setting they started with.
func TestSkipBasePrompt(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Plan", PromptTemplate: "{{.Input}}"}})
	ctx := context.Background()
	agents, _ := h.store.ListAgents(ctx)
	a := agents[0]
	a.SkipBasePrompt = true
	if err := h.store.UpdateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)
	c := h.fake.Calls()[0]
	if !strings.HasPrefix(c.System, "sys\n\n") || strings.Contains(c.System, strings.TrimSuffix(prompt.WithBase("X"), "X")) ||
		!strings.Contains(c.System, "<project_context>\nGo service\n</project_context>") {
		t.Fatalf("system = %q", c.System)
	}
	if !h.steps(id)[0].SkipBasePrompt {
		t.Fatal("flag not snapshotted")
	}
	a.SkipBasePrompt = false
	if err := h.store.UpdateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(h.enqueue("y"), store.RunSucceeded)
	if c := h.fake.Calls()[1]; !strings.HasPrefix(c.System, prompt.WithBase("sys")) {
		t.Fatalf("base prompt missing after re-enabling: %.200q", c.System)
	}
}

// TestTechPrefs: steps get the tech preferences (issue #184).
func TestTechPrefs(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "A", PromptTemplate: "Do X"}})
	if err := h.store.SetSetting(context.Background(), store.SettingTechPrefs, `{"language":"Go"}`); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.waitStatus(h.enqueue("x"), store.RunSucceeded)
	if c := h.fake.Calls()[0]; !strings.Contains(c.System, "<tech_preferences>\n- Language: Go\n</tech_preferences>") {
		t.Fatalf("system %q", c.System)
	}
}
