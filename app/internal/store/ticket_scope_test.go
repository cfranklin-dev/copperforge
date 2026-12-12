package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestScopeNotesSection(t *testing.T) {
	base := "# Shop\n\n## Rules\n\nSingle user only."
	with := WithScopeNotes(base, []string{"Accounts are\nin scope."})
	if !strings.HasPrefix(with, base+"\n\n"+ScopeHeading) || !strings.HasSuffix(with, "\n- Accounts are in scope.") {
		t.Fatalf("with: %q", with)
	}
	if again := WithScopeNotes(with, []string{"Accounts are in scope."}); again != with {
		t.Fatalf("not idempotent: %q", again)
	}
	if got := WithScopeNotes(with, nil); got != base {
		t.Fatalf("without: %q", got)
	}
	// Text after the section survives.
	if got := WithoutScopeNotes(with + "\n\n## Later\n\nText."); !strings.Contains(got, "## Later\n\nText.") || strings.Contains(got, "Accounts") {
		t.Fatalf("later section: %q", got)
	}
	if got := WithScopeNotes("plain \n", nil); got != "plain \n" {
		t.Fatalf("context without a section changed: %q", got)
	}
}

func TestTicketScope(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	start := time.Now().Add(-time.Minute)
	pid, _ := s.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main", Context: "Single user only."})
	if p, _ := s.GetProject(ctx, pid); p.ScopeCheck {
		t.Fatal("scope check on by default")
	}
	if err := s.SetProjectScopeCheck(ctx, pid, true); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, pid); !p.ScopeCheck {
		t.Fatal("scope check not saved")
	}
	tid, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Accounts", Type: "feature", Priority: "normal"})
	if err := s.ApproveTicketScope(ctx, tid); !errors.Is(err, ErrConflict) {
		t.Fatalf("approve without a check: %v", err)
	}
	if err := s.AddTicketScope(ctx, TicketScope{TicketID: tid, State: ScopePending, Reason: "r", ModelUsage: ModelUsage{Model: "m", Input: 5, Output: 1}}); err != nil {
		t.Fatal(err)
	}
	if tk, _ := s.GetTicket(ctx, tid); !tk.NeedsScope() {
		t.Fatal("ticket does not wait")
	}
	if err := s.DeclineTicketScope(ctx, TicketComment{TicketID: tid, Author: "Administrator", Body: "No."}); err != nil {
		t.Fatal(err)
	}
	tk, _ := s.GetTicket(ctx, tid)
	if tk.Status != "closed" || tk.Scope != ScopeDeclined || tk.Comments != 1 {
		t.Fatalf("declined ticket: %+v", tk)
	}
	if err := s.DeclineTicketScope(ctx, TicketComment{TicketID: tid, Body: "No."}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second decline: %v", err)
	}
	if err := s.ApproveTicketScope(ctx, tid); err != nil { // reopened, reconsidered
		t.Fatal(err)
	}

	// A change goes drafting -> pending -> accepted, and its note outlives
	// a rewritten context.
	id, err := s.CreateScopeChange(ctx, pid, tid)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AcceptScopeChange(ctx, pid, id, "n", "Single user only.", "x", 1000); !errors.Is(err, ErrConflict) {
		t.Fatalf("accept while drafting: %v", err)
	}
	if err := s.SaveScopeDraft(ctx, ScopeChange{ID: id, Note: "draft", Edits: []ContextEdit{{Old: "a", New: "b"}}, ModelUsage: ModelUsage{Model: "m", Input: 7}}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetScopeChange(ctx, pid, id); c.Status != ChangePending || c.Edits[0].New != "b" || c.TicketTitle != "Accounts" {
		t.Fatalf("draft: %+v", c)
	}
	if err := s.AcceptScopeChange(ctx, pid, id, "n", "stale", "x", 1000); !errors.Is(err, ErrContextChanged) {
		t.Fatalf("stale context: %v", err)
	}
	if err := s.AcceptScopeChange(ctx, pid, id, "n", "Single user only.", "x", 20); !errors.Is(err, ErrContextTooLong) {
		t.Fatalf("too long: %v", err)
	}
	if err := s.AcceptScopeChange(ctx, pid, id, "Accounts are in scope.", "Single user only.", "Many users.", 1000); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishProjectAnalysis(ctx, pid, "Rewritten.", ""); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, pid); !strings.HasPrefix(p.Context, "Rewritten.\n\n"+ScopeHeading) || !strings.Contains(p.Context, "- Accounts are in scope.") {
		t.Fatalf("context after a rewrite: %q", p.Context)
	}
	if err := s.RemoveScopeChange(ctx, pid, id); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.GetProject(ctx, pid); p.Context != "Rewritten." {
		t.Fatalf("context after removal: %q", p.Context)
	}

	// The calls count in the cost and balance totals.
	for name, f := range map[string]func() ([]ModelUsage, error){
		"project": func() ([]ModelUsage, error) { return s.ProjectInterpreterUsage(ctx, pid) },
		"since":   func() ([]ModelUsage, error) { return s.UsageSince(ctx, start) },
	} {
		if u, err := f(); err != nil || len(u) != 1 || u[0].Input != 12 {
			t.Fatalf("%s usage: %+v %v", name, u, err)
		}
	}
}
