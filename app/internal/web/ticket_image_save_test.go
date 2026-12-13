package web

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestSaveTicketImage checks issue #196: the Coder of a ticket's run, also
// in a sub-workflow, can save an attached image as a file. It reaches the
// commit unchanged; wrong numbers, extensions and paths are refused, and
// read-only steps, other agents and runs without a ticket have no such tool.
func TestSaveTicketImage(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}) // also creates the built-in agents
	projects, err := e.store.ListProjects(ctx)
	if err != nil || len(projects) != 1 {
		t.Fatalf("projects: %d, %v", len(projects), err)
	}
	pid := projects[0].ID
	coder, err := e.store.BuiltinAgent(ctx, store.BuiltinCoder)
	if err != nil {
		t.Fatal(err)
	}
	summarizer, err := e.store.BuiltinAgent(ctx, store.BuiltinSummarizer)
	if err != nil {
		t.Fatal(err)
	}
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Get"}, []store.Step{
		{Name: "Look", AgentID: coder.ID, PromptTemplate: "look", RepoAccess: store.RepoRead},
		{Name: "Other", AgentID: summarizer.ID, PromptTemplate: "other", RepoAccess: store.RepoWrite},
		{Name: "Code", AgentID: coder.ID, PromptTemplate: "code", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit, PromptTemplate: "feat: logo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	outer, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Outer"}, []store.Step{
		{Name: "Fan", Kind: store.StepWorkflows, SubWorkflows: itoa(wid)},
	})
	if err != nil {
		t.Fatal(err)
	}
	logo := testPNG(100)
	ticket, err := e.store.CreateTicket(ctx, store.Ticket{ProjectID: pid, Title: "Use this logo", Type: "feature", Priority: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.AddTicketImages(ctx, ticket, [][]byte{logo}); err != nil {
		t.Fatal(err)
	}

	offered := map[string]bool{}
	var results []llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		step := strings.TrimSpace(req.Prompt)
		offered[step] = hasTool(req, saveImageTool)
		if step == "code" {
			results = nil
			for _, in := range []string{`{"number":1,"path":"img/logo.png"}`, `{"number":2,"path":"img/b.png"}`,
				`{"number":1,"path":"app.js"}`, `{"number":1,"path":"../x.png"}`, `{"number":1}`} {
				results = append(results, req.RunTool(ctx, llm.ToolCall{Name: saveImageTool, Input: json.RawMessage(in)}))
			}
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()

	check := func(commitRun int64) {
		t.Helper()
		if !offered["code"] || offered["look"] || offered["other"] {
			t.Fatalf("offered: %v", offered)
		}
		if results[0].IsError || strings.Contains(results[0].Content, string(logo)) {
			t.Fatalf("save: %+v", results[0])
		}
		for i, r := range results[1:] {
			if !r.IsError {
				t.Errorf("call %d was not refused: %+v", i+1, r)
			}
		}
		changes, err := e.store.CommittedChanges(ctx, commitRun)
		if err != nil || len(changes) != 1 || changes[0].Path != "img/logo.png" || changes[0].Content != string(logo) || changes[0].CommitHash == "" {
			t.Fatalf("changes: %d, %v", len(changes), err)
		}
	}

	id, err := e.store.CreateTicketRun(ctx, wid, ticket, "ticket", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.engine.Notify()
	e.waitRun(id, store.RunSucceeded)
	check(id)

	// A sub-workflow run works on its parent's ticket.
	parent, err := e.store.CreateTicketRun(ctx, outer, ticket, "ticket", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.srv.engine.Notify()
	e.waitRun(parent, store.RunSucceeded)
	children, err := e.store.ListChildRuns(ctx, parent, mustSteps(t, e, parent)[0].ID)
	if err != nil || len(children) != 1 || children[0].TicketID != 0 {
		t.Fatalf("children: %+v, %v", children, err)
	}
	check(children[0].ID)
	for _, c := range e.fake.Calls()[3:] {
		if !hasTool(c, "view_ticket_image") {
			t.Error("a sub-workflow step cannot view the ticket's images")
		}
	}

	// Without a ticket there is nothing to save.
	manual, err := e.store.CreateRun(ctx, wid, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	e.srv.engine.Notify()
	e.waitRun(manual, store.RunSucceeded)
	if offered["code"] || !results[0].IsError {
		t.Fatalf("manual run: offered=%v %+v", offered["code"], results[0])
	}
}

func mustSteps(t *testing.T, e *testEnv, runID int64) []store.RunStep {
	t.Helper()
	steps, err := e.store.ListRunSteps(context.Background(), runID)
	if err != nil || len(steps) == 0 {
		t.Fatalf("steps of run %d: %v", runID, err)
	}
	return steps
}
