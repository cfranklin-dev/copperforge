package store

import (
	"context"
	"testing"
	"time"
)

// TestProjectRunUsage covers issue #104: per-run usage rolls sub-workflow
// runs up to their parent, carries the ticket, includes retried attempts,
// excludes other projects and adds up to the project total.
func TestProjectRunUsage(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, aid := fixture(t, s)
	otherPID, _ := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})
	wfID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	subID, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Sub"}, []Step{{Name: "S", AgentID: aid, PromptTemplate: "x"}})
	otherWF, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: otherPID, Name: "O"}, []Step{{Name: "One", AgentID: aid, PromptTemplate: "x"}})
	finish := func(runID int64, model string, in int64, status string) {
		t.Helper()
		steps, _ := s.ListRunSteps(ctx, runID)
		_ = s.StartRunStep(ctx, steps[0].ID, "p")
		if err := s.FinishRunStep(ctx, runID, steps[0].ID, StepResult{Status: status, Output: "o", ServedModel: model,
			InputTokens: in, OutputTokens: 1}); err != nil {
			t.Fatal(err)
		}
	}
	tid, err := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Broken login", Type: "bug", Priority: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	ticketRun, err := s.CreateTicketRun(ctx, wfID, tid, "x", nil)
	if err != nil {
		t.Fatal(err)
	}
	finish(ticketRun, "claude-opus-5-5", 100, StepSucceeded)
	steps, _ := s.ListRunSteps(ctx, ticketRun)
	child, err := s.CreateChildRun(ctx, subID, ticketRun, steps[0].ID, "x")
	if err != nil {
		t.Fatal(err)
	}
	finish(child, "claude-opus-5-5", 50, StepSucceeded)

	manual, _ := s.CreateRun(ctx, wfID, "manual", "y")
	finish(manual, "claude-opus-5-5", 70, StepFailed)
	_ = s.FinishRun(ctx, manual, RunFailed, "boom", StepSkipped)
	if err := s.RetryRun(ctx, manual); err != nil {
		t.Fatal(err)
	}
	finish(manual, "mystery-model", 30, StepSucceeded)

	o, _ := s.CreateRun(ctx, otherWF, "manual", "z")
	finish(o, "claude-opus-5-5", 999, StepSucceeded)

	rows, err := s.ProjectRunUsage(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	byRun := map[int64][]RunModelUsage{}
	var total int64
	for _, u := range rows {
		byRun[u.RunID] = append(byRun[u.RunID], u)
		total += u.Input
	}
	if len(byRun) != 2 {
		t.Fatalf("want 2 top-level runs, got %+v", rows)
	}
	tr := byRun[ticketRun]
	if len(tr) != 1 || tr[0].Input != 150 || tr[0].Calls != 2 || tr[0].TicketID != tid || tr[0].TicketTitle != "Broken login" ||
		tr[0].WorkflowName != "W" || tr[0].Trigger != "ticket" || tr[0].CreatedAt.IsZero() {
		t.Fatalf("ticket run usage %+v", tr)
	}
	mr := byRun[manual]
	if len(mr) != 2 || mr[0].Model != "claude-opus-5-5" || mr[0].Input != 70 || mr[1].Model != "mystery-model" || mr[1].Input != 30 || mr[0].TicketID != 0 {
		t.Fatalf("manual run usage (retried attempt kept) %+v", mr)
	}
	all, _ := s.ProjectUsageSince(ctx, pid, time.Time{})
	var want int64
	for _, u := range all {
		want += u.Input
	}
	if total != want || total != 250 {
		t.Fatalf("per-run rows add up to %d, project total %d", total, want)
	}
}

// TestProjectChatUsage covers issue #104: a project's chat replies are
// totalled per model; other projects' chats are not.
func TestProjectChatUsage(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := fixture(t, s)
	otherPID, _ := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})
	reply := func(project int64, in int64) {
		t.Helper()
		chatID, err := s.CreateChat(ctx, project, "claude-sonnet-5-5")
		if err != nil {
			t.Fatal(err)
		}
		_, replyID, err := s.AddChatTurn(ctx, chatID, project, "claude-sonnet-5-5", "hi")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishChatMessage(ctx, ChatMessage{ID: replyID, Content: "hello", Status: ChatDone, InputTokens: in, OutputTokens: 2}); err != nil {
			t.Fatal(err)
		}
	}
	reply(pid, 10)
	reply(pid, 5)
	reply(otherPID, 1000)
	us, err := s.ProjectChatUsage(ctx, pid)
	if err != nil || len(us) != 1 || us[0].Model != "claude-sonnet-5-5" || us[0].Input != 15 || us[0].Output != 4 {
		t.Fatalf("chat usage %+v %v", us, err)
	}
}
