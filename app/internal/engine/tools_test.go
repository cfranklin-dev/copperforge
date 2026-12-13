package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/forge"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/prompt"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

type fakeWS struct {
	mu    sync.Mutex
	files map[string]string
}

func (w *fakeWS) List(context.Context, string) ([]string, error) { return []string{"main.go"}, nil }
func (w *fakeWS) Read(_ context.Context, p string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t, ok := w.files[p]; ok {
		return t, nil
	}
	return "", repotools.ErrNotFound
}
func (w *fakeWS) Write(_ context.Context, p, c string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.files[p] = c
	return nil
}
func (w *fakeWS) Delete(context.Context, string) error { return nil }

type fakeWorkspaces struct {
	ws    *fakeWS
	err   error
	steps []int64
}

func (f *fakeWorkspaces) ForStep(_ context.Context, _ store.Run, stepID int64) (repotools.Workspace, error) {
	f.steps = append(f.steps, stepID)
	if f.err != nil {
		return nil, f.err
	}
	return f.ws, nil
}

type fakeToolSession struct{ tools []llm.Tool }

func (f fakeToolSession) Tools() []llm.Tool                                { return f.tools }
func (f fakeToolSession) Instructions() string                             { return "" }
func (f fakeToolSession) IsTool(string) bool                               { return false }
func (f fakeToolSession) Run(context.Context, llm.ToolCall) llm.ToolResult { return llm.ToolResult{} }

// TestStepRequestLimit checks which steps get the higher request limit
// (issue #182): the app builder and steps whose dev node tools work.
func TestStepRequestLimit(t *testing.T) {
	build, _ := profile.Lookup(profile.Build)
	node := fakeToolSession{tools: []llm.Tool{{Name: "dev_node_check"}}}
	for name, c := range map[string]struct {
		st   store.RunStep
		dn   ToolSession
		want int
	}{
		"plain":       {store.RunStep{AgentName: "Coder", RepoAccess: store.RepoWrite}, nil, 0},
		"builder":     {store.RunStep{AgentName: build.Name, RepoAccess: store.RepoWrite}, nil, LongMaxToolTurns},
		"dev node":    {store.RunStep{AgentName: "Coder", RepoAccess: store.RepoWrite, NodeTools: true}, node, LongMaxToolTurns},
		"no dev node": {store.RunStep{AgentName: "Coder", RepoAccess: store.RepoWrite, NodeTools: true}, fakeToolSession{}, 0},
	} {
		req := StepRequest(c.st, llm.Model{ID: "m"}, "x", prompt.Project{}, nil, c.dn, nil, false, 0)
		if req.MaxToolTurns != c.want {
			t.Errorf("%s: limit %d, want %d", name, req.MaxToolTurns, c.want)
		}
		if !strings.Contains(req.System, "together in one message") {
			t.Errorf("%s: the tool instructions do not ask for grouped calls", name)
		}
	}
}

// TestStepRequestLimitFails checks that a step out of requests fails with
// advice and that later steps do not run (issue #182).
func TestStepRequestLimitFails(t *testing.T) {
	for want, c := range map[string]struct {
		res llm.Result
		err error
	}{
		"60 requests": {llm.Result{Text: "half"}, fmt.Errorf("%w (60 requests)", llm.ErrToolTurns)},
		// The agent wrapped up in time but says work is missing.
		"unfinished: the tests": {llm.Result{Text: "half", StopReason: "end_turn", Unfinished: "the tests"}, nil},
	} {
		h := newHarness(t, []store.Step{
			{Name: "Write", PromptTemplate: "write", RepoAccess: store.RepoWrite},
			{Name: "Next", PromptTemplate: "next"},
		})
		h.engine.opts.Workspaces = &fakeWorkspaces{ws: &fakeWS{files: map[string]string{}}}
		h.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) { return c.res, c.err }
		h.start()
		id := h.enqueue("x")
		h.waitStatus(id, store.RunFailed)
		st := h.steps(id)[0]
		if st.Status != store.StepFailed || st.Output != "half" || !strings.Contains(st.Error, want) || !strings.Contains(st.Error, "smaller task") {
			t.Fatalf("step %s, output %q, error %q", st.Status, st.Output, st.Error)
		}
		if n := len(h.fake.Calls()); n != 1 {
			t.Fatalf("%s: %d model calls", want, n)
		}
	}
}

// TestRetryKeepsStagedChanges checks that a retried step keeps what its
// failed attempt staged and that only the sent prompt says so.
func TestRetryKeepsStagedChanges(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Write", PromptTemplate: "write", RepoAccess: store.RepoWrite}})
	h.engine.opts.Workspaces = &fakeWorkspaces{ws: &fakeWS{files: map[string]string{}}}
	ctx := context.Background()
	var mu sync.Mutex
	var runID, stepID int64
	attempt := 0
	h.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) {
		mu.Lock()
		defer mu.Unlock()
		if attempt++; attempt == 1 {
			_ = h.store.AddRunChange(ctx, runID, stepID, "a.go", "package a\n", false)
			_ = h.store.AddRunChange(ctx, runID, stepID, "old.go", "", true)
			return llm.Result{Text: "half"}, llm.ErrToolTurns
		}
		return llm.Result{Text: "done", FinalText: "done", ToolCalls: 1, StopReason: "end_turn"}, nil
	}
	mu.Lock()
	runID = h.enqueue("x")
	stepID = h.steps(runID)[0].ID
	mu.Unlock()
	h.start()
	h.waitStatus(runID, store.RunFailed)
	if err := h.engine.Retry(ctx, runID); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(runID, store.RunSucceeded)

	calls := h.fake.Calls()
	if len(calls) != 2 || calls[0].Prompt != "write" {
		t.Fatalf("%d calls, first prompt %q", len(calls), calls[0].Prompt)
	}
	for _, want := range []string{"write\n\n<earlier_attempt>", "- a.go (written)", "- old.go (deleted)"} {
		if !strings.Contains(calls[1].Prompt, want) {
			t.Errorf("retry prompt lacks %q: %q", want, calls[1].Prompt)
		}
	}
	st := h.steps(runID)[0]
	if st.Prompt != "write" {
		t.Errorf("stored prompt %q", st.Prompt)
	}
	if !strings.Contains(st.Passed(), "- a.go (written)") {
		t.Errorf("passed result lacks the kept file: %q", st.Passed())
	}
	if pend, _ := h.store.PendingChanges(ctx, runID); len(pend) != 2 || pend[0].Content != "package a\n" {
		t.Errorf("pending %+v", pend)
	}
}

// TestRepoToolsInSteps checks that steps get the tools of their access
// level, that tool calls reach the workspace and that steps without access
// get none (issue #23).
func TestRepoToolsInSteps(t *testing.T) {
	h := newHarness(t, []store.Step{
		{Name: "Read", PromptTemplate: "read {{.Input}}", RepoAccess: store.RepoRead},
		{Name: "Write", PromptTemplate: "write", RepoAccess: store.RepoWrite},
		{Name: "Plain", PromptTemplate: "plain"},
	})
	wss := &fakeWorkspaces{ws: &fakeWS{files: map[string]string{"main.go": "package main\n"}}}
	h.engine.opts.Workspaces = wss
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		var text string
		switch {
		case strings.HasPrefix(req.Prompt, "read"):
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"main.go"}`)})
			text = "saw " + r.Content
		case req.Prompt == "write":
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"new.go","content":"package new\n"}`)})
			text = r.Summary
		default:
			text = "plain"
		}
		return llm.Result{Text: text, StopReason: "end_turn"}, nil
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)

	calls := h.fake.Calls()
	if len(calls[0].Tools) != 3 || len(calls[1].Tools) != 6 || calls[2].Tools != nil || calls[2].RunTool != nil {
		t.Fatalf("tools per step: %d %d %d", len(calls[0].Tools), len(calls[1].Tools), len(calls[2].Tools))
	}
	// Issues #51, #58, #59: the static base is cached on its own, tool loops
	// clear old tool results and get a task budget; single-turn steps do not.
	for i := 0; i < 2; i++ {
		if calls[i].SystemPrefix == "" || !strings.HasPrefix(calls[i].System, calls[i].SystemPrefix) ||
			!calls[i].ClearToolUses || calls[i].TaskBudget != ToolTaskBudget {
			t.Fatalf("tool step %d request: prefix %d, clear %v, budget %d", i, len(calls[i].SystemPrefix), calls[i].ClearToolUses, calls[i].TaskBudget)
		}
	}
	if calls[2].ClearToolUses || calls[2].TaskBudget != 0 || !strings.HasPrefix(calls[2].System, calls[2].SystemPrefix) {
		t.Fatal("single-turn step got tool-loop settings")
	}
	if !strings.Contains(calls[0].System, "read-only") || !strings.Contains(calls[1].System, "commit step") {
		t.Fatalf("system prompts lack tool instructions: %q / %q", calls[0].System, calls[1].System)
	}
	steps := h.steps(id)
	if steps[0].Output != "saw package main\n" || wss.ws.files["new.go"] != "package new\n" {
		t.Fatalf("outputs %q, files %v", steps[0].Output, wss.ws.files)
	}
	if len(wss.steps) != 2 {
		t.Fatalf("workspace opened for %d steps", len(wss.steps))
	}
}

type fakeForges struct {
	mu  sync.Mutex
	c   *forge.Client
	err error
}

func (f *fakeForges) Forge(context.Context, int64) (*forge.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.c, f.err
}

// TestForgeToolsInSteps checks that steps with repository access also get
// the issue and pull request tools when the project's remote is on a
// supported forge, and that a forge lookup failure only drops those tools
// (issue #24).
func TestForgeToolsInSteps(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/acme/shop/issues/3" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"number":3,"title":"Login fails","state":"open","body":"Steps to reproduce"}`)
	}))
	defer srv.Close()
	fc, err := forge.New(srv.URL+"/acme/shop.git", "")
	if err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, []store.Step{
		{Name: "Read", PromptTemplate: "read", RepoAccess: store.RepoRead},
		{Name: "Plain", PromptTemplate: "plain"},
	})
	h.engine.opts.Workspaces = &fakeWorkspaces{ws: &fakeWS{files: map[string]string{}}}
	forges := &fakeForges{c: fc}
	h.engine.opts.Forges = forges
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.RunTool == nil {
			return llm.Result{Text: "plain", StopReason: "end_turn"}, nil
		}
		r := req.RunTool(ctx, llm.ToolCall{Name: forge.ReadIssue, Input: json.RawMessage(`{"number":3}`)})
		return llm.Result{Text: r.Content, StopReason: "end_turn"}, nil
	}
	h.start()
	id := h.enqueue("x")
	h.waitStatus(id, store.RunSucceeded)
	calls := h.fake.Calls()
	if len(calls[0].Tools) != 3+len(forge.Tools()) || calls[1].Tools != nil {
		t.Fatalf("tools: %d / %d", len(calls[0].Tools), len(calls[1].Tools))
	}
	if !strings.Contains(calls[0].System, "<forge_tools>") || !strings.Contains(calls[0].System, "acme/shop") {
		t.Fatalf("system prompt lacks forge instructions")
	}
	if out := h.steps(id)[0].Output; !strings.Contains(out, "Issue #3 [open]: Login fails") || !strings.Contains(out, "Steps to reproduce") {
		t.Fatalf("output %q", out)
	}

	// A failing lookup leaves the repository tools in place.
	forges.mu.Lock()
	forges.c, forges.err = nil, errors.New("db gone")
	forges.mu.Unlock()
	id = h.enqueue("y")
	h.waitStatus(id, store.RunSucceeded)
	calls = h.fake.Calls()
	if last := calls[len(calls)-2]; len(last.Tools) != 3 || strings.Contains(last.System, "<forge_tools>") {
		t.Fatalf("after lookup failure: %d tools", len(last.Tools))
	}
}

func TestRepoToolsUnavailableFailsStep(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Read", PromptTemplate: "x", RepoAccess: store.RepoRead}})
	h.engine.opts.Workspaces = &fakeWorkspaces{err: errors.New("remote unreachable")}
	h.start()
	id := h.enqueue("x")
	r := h.waitStatus(id, store.RunFailed)
	if !strings.Contains(r.Error, "remote unreachable") || len(h.fake.Calls()) != 0 {
		t.Fatalf("error %q, %d calls", r.Error, len(h.fake.Calls()))
	}
}

type fakeCommitter struct {
	mu   sync.Mutex
	msgs []string
}

func (f *fakeCommitter) CommitRun(_ context.Context, _ int64, msg string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, msg)
	return "Committed 1 file change(s)", nil
}

func (f *fakeCommitter) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

// TestCommitStepWaitsForApproval checks that a commit step with an approval
// gate commits only after approval, and never after a rejection (issue #19).
func TestCommitStepWaitsForApproval(t *testing.T) {
	steps := func() []store.Step {
		return []store.Step{
			{Name: "Edit", PromptTemplate: "edit {{.Input}}"},
			{Name: "Commit", Kind: store.StepCommit, PromptTemplate: "Fix: {{.Input}}", RequiresApproval: true},
		}
	}
	h := newHarness(t, steps())
	com := &fakeCommitter{}
	h.engine.opts.Committer = com
	h.start()
	id := h.enqueue("login bug")
	h.waitStatus(id, store.RunAwaitingApproval)
	if len(com.calls()) != 0 {
		t.Fatal("committed before approval")
	}
	if err := h.engine.Approve(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, store.RunSucceeded)
	msgs := com.calls()
	if len(msgs) != 1 || !strings.HasPrefix(msgs[0], "Fix: login bug\n\n") || !strings.Contains(msgs[0], "AgentFlow-Run: ") {
		t.Fatalf("commit messages = %q", msgs)
	}
	st := h.steps(id)[1]
	if st.Status != store.StepSucceeded || st.Output != "Committed 1 file change(s)" || st.Prompt != msgs[0] {
		t.Fatalf("commit step = %+v", st)
	}
	if n := len(h.fake.Calls()); n != 1 {
		t.Fatalf("commit step called the model (%d calls)", n)
	}

	id2 := h.enqueue("other")
	h.waitStatus(id2, store.RunAwaitingApproval)
	if err := h.engine.Reject(context.Background(), id2, "not yet"); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id2, store.RunCanceled)
	if len(com.calls()) != 1 {
		t.Fatal("rejected commit step committed")
	}
}
