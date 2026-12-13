package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTicketQuestions(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	other, _ := s.CreateProject(ctx, Project{Name: "Other", DefaultBranch: "main"})

	// The project toggle defaults to off.
	if p, _ := s.GetProject(ctx, pid); p.TicketInterpreter {
		t.Fatal("interpreter on by default")
	}
	if err := s.SetProjectTicketInterpreter(ctx, pid, true); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, pid); !p.TicketInterpreter {
		t.Fatal("interpreter not turned on")
	}
	if err := s.SetProjectTicketInterpreter(ctx, 999, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing project: %v", err)
	}

	tid, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Broken", Type: "bug", Priority: "normal"})
	if _, err := s.GetTicketQuestions(ctx, tid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no questions yet: %v", err)
	}
	if err := s.ResolveTicketQuestions(ctx, tid, QuestionsAnswered, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve without questions: %v", err)
	}
	fields := []QuestionField{
		{ID: "q1", Label: "Which page?", Type: QuestionText, Required: true},
		{ID: "q2", Label: "Browser?", Type: QuestionChoice, Options: []string{"Firefox", "Chrome"}},
	}
	if _, err := s.AddTicketQuestions(ctx, TicketQuestions{TicketID: tid, State: QuestionsPending, Intent: "Fix checkout",
		Fields: fields, ModelUsage: ModelUsage{Model: "claude-sonnet-5-5", Input: 100, CacheRead: 20, CacheWrite: 10, Output: 30}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTicketQuestions(ctx, TicketQuestions{TicketID: tid, State: QuestionsNone}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second interpretation: %v", err)
	}
	q, err := s.GetTicketQuestions(ctx, tid)
	if err != nil || !q.Pending() || !q.Asked() || len(q.Fields) != 2 || q.Fields[1].Options[1] != "Chrome" || q.Intent != "Fix checkout" || q.Output != 30 {
		t.Fatalf("questions: %+v %v", q, err)
	}
	if tk, _ := s.GetTicket(ctx, tid); !tk.NeedsInfo {
		t.Fatal("ticket does not need info")
	}

	// Only the first resolution wins.
	if err := s.ResolveTicketQuestions(ctx, tid, QuestionsAnswered, map[string]string{"q1": "/cart"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveTicketQuestions(ctx, tid, QuestionsSkipped, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("second resolution: %v", err)
	}
	if err := s.ResolveTicketQuestions(ctx, tid, QuestionsPending, nil); err == nil {
		t.Fatal("resolved back to pending")
	}
	q, _ = s.GetTicketQuestions(ctx, tid)
	if q.State != QuestionsAnswered || q.Answers["q1"] != "/cart" || q.AnsweredAt == nil {
		t.Fatalf("answered: %+v", q)
	}
	if tk, _ := s.GetTicket(ctx, tid); tk.NeedsInfo {
		t.Fatal("answered ticket still needs info")
	}

	// A follow-up has its own round (issue #190); the latest one counts.
	fu, _ := s.CreateTicket(ctx, Ticket{ProjectID: other, Title: "Again", Type: "bug", Priority: "normal"})
	_, _ = s.AddTicketQuestions(ctx, TicketQuestions{TicketID: fu, State: QuestionsNone})
	if _, err := s.AddTicketQuestions(ctx, TicketQuestions{TicketID: fu, Round: 1, State: QuestionsPending, Fields: fields}); err != nil {
		t.Fatal(err)
	}
	if q, err := s.GetTicketQuestions(ctx, fu); err != nil || q.Round != 1 || !q.Pending() {
		t.Fatalf("latest round: %+v %v", q, err)
	}
	if err := s.ResolveTicketQuestions(ctx, fu, QuestionsAnswered, map[string]string{"q1": "/pay"}); err != nil {
		t.Fatal(err)
	}
	if qs, err := s.ListTicketQuestions(ctx, fu); err != nil || len(qs) != 2 || qs[0].State != QuestionsNone || qs[1].Answers["q1"] != "/pay" {
		t.Fatalf("rounds: %+v %v", qs, err)
	}

	// Usage is counted per project and in the balance tracker.
	t2, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Clear", Type: "bug", Priority: "normal"})
	_, _ = s.AddTicketQuestions(ctx, TicketQuestions{TicketID: t2, State: QuestionsNone, ModelUsage: ModelUsage{Model: "claude-sonnet-5-5", Input: 1, Output: 2}})
	t3, _ := s.CreateTicket(ctx, Ticket{ProjectID: other, Title: "Elsewhere", Type: "bug", Priority: "normal"})
	_, _ = s.AddTicketQuestions(ctx, TicketQuestions{TicketID: t3, State: QuestionsFailed, ModelUsage: ModelUsage{Model: "claude-sonnet-5-5", Input: 1000}})
	usage, err := s.ProjectInterpreterUsage(ctx, pid)
	if err != nil || len(usage) != 1 || usage[0].Input != 101 || usage[0].CacheRead != 20 || usage[0].CacheWrite != 10 || usage[0].Output != 32 {
		t.Fatalf("project usage: %+v %v", usage, err)
	}
	all, err := s.UsageSince(ctx, time.Now().Add(-time.Hour))
	if err != nil || len(all) != 1 || all[0].Input != 1101 {
		t.Fatalf("usage since: %+v %v", all, err)
	}

	// Questions go with their ticket.
	if err := s.DeleteTicket(ctx, tid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTicketQuestions(ctx, tid); !errors.Is(err, ErrNotFound) {
		t.Fatalf("questions survived their ticket: %v", err)
	}
}
