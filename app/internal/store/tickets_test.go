package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUsersAndMemberships(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p1, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	p2, _ := s.CreateProject(ctx, Project{Name: "Two", DefaultBranch: "main"})

	id, err := s.CreateUser(ctx, User{Username: "alice", DisplayName: "Alice", ProjectIDs: []int64{p1}}, "hash1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, User{Username: "ALICE"}, "x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate username: %v", err)
	}
	gotID, hash, admin, err := s.UserLogin(ctx, "Alice")
	if err != nil || gotID != id || hash != "hash1" || admin {
		t.Fatalf("login lookup: %d %q %v %v", gotID, hash, admin, err)
	}
	if ok, _ := s.IsMember(ctx, id, p1); !ok {
		t.Fatal("not a member of p1")
	}
	if ok, _ := s.IsMember(ctx, id, p2); ok {
		t.Fatal("member of p2")
	}

	// A session for the user; a password change ends it.
	if err := s.CreateSession(ctx, Session{IDHash: "h", CSRFToken: "c", UserID: id, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if sess, err := s.GetSession(ctx, "h"); err != nil || sess.UserID != id {
		t.Fatalf("session: %+v %v", sess, err)
	}
	u, _ := s.GetUser(ctx, id)
	u.ProjectIDs = []int64{p2}
	if err := s.UpdateUser(ctx, u, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "h"); err != nil {
		t.Fatal("membership change without a password ended the session")
	}
	if err := s.UpdateUser(ctx, u, "hash2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "h"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session survived a password change: %v", err)
	}
	// Granting or revoking administrator rights ends the sessions too
	// (issue #86); the flag is stored and returned by the login lookup.
	for _, admin := range []bool{true, false} {
		if err := s.CreateSession(ctx, Session{IDHash: "a", CSRFToken: "c", UserID: id, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		u.Admin = admin
		if err := s.UpdateUser(ctx, u, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetSession(ctx, "a"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("session survived admin=%v: %v", admin, err)
		}
		if got, _ := s.GetUser(ctx, id); got.Admin != admin {
			t.Fatalf("stored admin %v, want %v", got.Admin, admin)
		}
		if _, _, got, _ := s.UserLogin(ctx, "alice"); got != admin {
			t.Fatalf("login lookup admin %v, want %v", got, admin)
		}
	}
	if err := s.UpdateUser(ctx, User{ID: id + 100, Username: "ghost"}, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update of a missing user: %v", err)
	}
	if admin, err := s.CreateUser(ctx, User{Username: "boss", Admin: true}, "h"); err != nil {
		t.Fatal(err)
	} else if got, _ := s.GetUser(ctx, admin); !got.Admin {
		t.Fatal("created administrator not flagged")
	}

	projects, _ := s.MemberProjects(ctx, id)
	if len(projects) != 1 || projects[0].ID != p2 {
		t.Fatalf("member projects: %+v", projects)
	}

	// Deleting the user ends sessions and keeps tickets without an owner.
	_ = s.CreateSession(ctx, Session{IDHash: "h2", CSRFToken: "c", UserID: id, ExpiresAt: time.Now().Add(time.Hour)})
	tid, err := s.CreateTicket(ctx, Ticket{ProjectID: p2, UserID: id, Title: "Broken", Type: "bug", Priority: "high"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteUser(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSession(ctx, "h2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("session survived user deletion: %v", err)
	}
	tk, err := s.GetTicket(ctx, tid)
	if err != nil || tk.UserID != 0 || tk.Submitter != "" {
		t.Fatalf("orphaned ticket: %+v %v", tk, err)
	}
}

func TestTicketsFilterAndComments(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p1, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	p2, _ := s.CreateProject(ctx, Project{Name: "Two", DefaultBranch: "main"})
	uid, _ := s.CreateUser(ctx, User{Username: "bob", ProjectIDs: []int64{p1}}, "h")

	a, _ := s.CreateTicket(ctx, Ticket{ProjectID: p1, UserID: uid, Title: "A", Type: "bug", Priority: "high"})
	_, _ = s.CreateTicket(ctx, Ticket{ProjectID: p1, Title: "B", Type: "feature", Priority: "low"})
	_, _ = s.CreateTicket(ctx, Ticket{ProjectID: p2, UserID: uid, Title: "C", Type: "task", Priority: "normal"})

	check := func(name string, f TicketFilter, want int) {
		t.Helper()
		got, err := s.ListTickets(ctx, f)
		if err != nil || len(got) != want {
			t.Errorf("%s: got %d tickets (%v), want %d", name, len(got), err, want)
		}
	}
	check("project", TicketFilter{ProjectID: p1}, 2)
	check("type", TicketFilter{ProjectID: p1, Type: "bug"}, 1)
	check("priority", TicketFilter{Priority: "low"}, 1)
	check("user", TicketFilter{UserID: uid}, 2)
	check("user member only", TicketFilter{UserID: uid, MemberOnly: true}, 1)
	check("status", TicketFilter{Status: "open"}, 3)
	check("newer than an hour ago", TicketFilter{CreatedAfter: time.Now().Add(-time.Hour)}, 3)
	check("older than an hour ago", TicketFilter{CreatedBefore: time.Now().Add(-time.Hour)}, 0)

	if err := s.UpdateTicketTriage(ctx, a, "resolved", "urgent", "bug"); err != nil {
		t.Fatal(err)
	}
	check("resolved", TicketFilter{Status: "resolved"}, 1)

	if _, err := s.AddTicketComment(ctx, TicketComment{TicketID: a, Author: "Administrator", Body: "Fixed"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddTicketComment(ctx, TicketComment{TicketID: a, UserID: uid, Author: "bob", Body: "Thanks"}); err != nil {
		t.Fatal(err)
	}
	cs, err := s.ListTicketComments(ctx, a)
	if err != nil || len(cs) != 2 || cs[0].UserID != 0 || cs[1].UserID != uid {
		t.Fatalf("comments: %+v %v", cs, err)
	}
	tk, _ := s.GetTicket(ctx, a)
	if tk.Comments != 2 || tk.Status != "resolved" || tk.Submitter != "bob" || tk.ProjectName != "One" {
		t.Fatalf("ticket: %+v", tk)
	}
	if err := s.DeleteTicket(ctx, a); err != nil {
		t.Fatal(err)
	}
	if cs, _ := s.ListTicketComments(ctx, a); len(cs) != 0 {
		t.Fatal("comments survived ticket deletion")
	}
}

// TestTicketRunsAndClose covers issue #36: a ticket run remembers its
// ticket and merge commit, CloseTicket closes with a comment, and deleting
// the ticket unlinks the run.
func TestTicketRunsAndClose(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "One", DefaultBranch: "main"})
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Flow"},
		[]Step{{Name: "Close", Kind: StepCloseTicket}})
	if err != nil {
		t.Fatal(err)
	}
	if steps, _ := s.ListSteps(ctx, wid); len(steps) != 1 || !steps[0].IsCloseTicket() || !steps[0].NoModel() {
		t.Fatalf("steps = %+v", steps)
	}
	tid, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, Title: "Bug", Type: "bug", Priority: "normal"})
	runID, err := s.CreateTicketRun(ctx, wid, tid, "input", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunMergeCommit(ctx, runID, "abc123"); err != nil {
		t.Fatal(err)
	}
	r, _ := s.GetRun(ctx, runID)
	if r.TicketID != tid || r.Trigger != "ticket" || r.MergeCommit != "abc123" {
		t.Fatalf("run = %+v", r)
	}
	if rs, _ := s.ListRunSteps(ctx, runID); len(rs) != 1 || !rs[0].IsCloseTicket() {
		t.Fatalf("run steps = %+v", rs)
	}
	if manual, _ := s.CreateRun(ctx, wid, "manual", ""); manual > 0 {
		if m, _ := s.GetRun(ctx, manual); m.TicketID != 0 || m.MergeCommit != "" {
			t.Fatalf("manual run = %+v", m)
		}
	}

	// Issue #161: a ticket with a submitter becomes resolved, one without
	// is closed.
	want := "closed"
	if tk, _ := s.GetTicket(ctx, tid); tk.UserID != 0 {
		want = "resolved"
	}
	prev, status, err := s.ResolveTicket(ctx, TicketComment{TicketID: tid, Author: "Copperforge", Body: "Fixed in abc123"})
	if err != nil || prev != "open" || status != want {
		t.Fatalf("resolve: %q %q %v", prev, status, err)
	}
	if tk, _ := s.GetTicket(ctx, tid); tk.Status != want || tk.Comments != 1 {
		t.Fatalf("ticket = %+v", tk)
	}
	if _, _, err := s.ResolveTicket(ctx, TicketComment{TicketID: 9999, Author: "Copperforge", Body: "x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing ticket: %v", err)
	}
	if err := s.DeleteTicket(ctx, tid); err != nil {
		t.Fatal(err)
	}
	if r, err := s.GetRun(ctx, runID); err != nil || r.TicketID != 0 {
		t.Fatalf("run after ticket deletion: %+v %v", r, err)
	}
}

func TestConfirmTicket(t *testing.T) {
	// Issue #161: confirming a resolved ticket closes or reopens it; stale
	// resolved tickets close with a comment.
	s := newTestStore(t)
	ctx := t.Context()
	pid, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	uid, err := s.CreateUser(ctx, User{Username: "u"}, "x")
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, UserID: uid, Title: "T", Type: "bug", Priority: "normal"})
	if err := s.ConfirmTicket(ctx, TicketComment{TicketID: tid, UserID: uid, Author: "u"}, true); !errors.Is(err, ErrConflict) {
		t.Fatalf("confirm an open ticket: %v", err)
	}
	if _, st, _ := s.ResolveTicket(ctx, TicketComment{TicketID: tid, Author: "C", Body: "done"}); st != "resolved" {
		t.Fatalf("status %q", st)
	}
	if err := s.ConfirmTicket(ctx, TicketComment{TicketID: tid, UserID: uid, Author: "u", Body: "nope"}, false); err != nil {
		t.Fatal(err)
	}
	if tk, _ := s.GetTicket(ctx, tid); tk.Status != "open" || tk.ResolvedAt != nil || tk.Comments != 2 {
		t.Fatalf("reopened = %+v", tk)
	}
	// Automatic follow-ups are capped, the notes are always kept (#190).
	// Questions left unanswered from before no longer wait.
	_, _ = s.AddTicketQuestions(ctx, TicketQuestions{TicketID: tid, State: QuestionsPending, Fields: []QuestionField{{ID: "q1", Label: "?", Type: QuestionText}}})
	for i, want := range []bool{true, true, false} {
		if ok, err := s.TakeTicketFollowup(ctx, tid, "nope", "done", 2); err != nil || ok != want {
			t.Fatalf("follow-up %d: %v %v", i+1, ok, err)
		}
	}
	if ok, err := s.TakeTicketFollowup(ctx, tid, "still no", "redone", 2); err != nil || ok {
		t.Fatalf("follow-up past the cap: %v %v", ok, err)
	}
	if tk, _ := s.GetTicket(ctx, tid); tk.Followups != 2 || tk.FollowupNotes != "still no" || tk.FollowupResolution != "redone" || tk.NeedsInfo {
		t.Fatalf("follow-up = %+v", tk)
	}
	_, _, _ = s.ResolveTicket(ctx, TicketComment{TicketID: tid, Author: "C", Body: "again"})
	if _, err := s.TakeTicketFollowup(ctx, tid, "x", "", 9); !errors.Is(err, ErrConflict) {
		t.Fatalf("follow-up of a resolved ticket: %v", err)
	}
	if ids, err := s.CloseStaleResolved(ctx, time.Now().Add(-time.Hour), "C", "auto"); err != nil || len(ids) != 0 {
		t.Fatalf("fresh: %v %v", ids, err)
	}
	if ids, err := s.CloseStaleResolved(ctx, time.Now().Add(time.Hour), "C", "auto"); err != nil || len(ids) != 1 || ids[0] != tid {
		t.Fatalf("stale: %v %v", ids, err)
	}
	if tk, _ := s.GetTicket(ctx, tid); tk.Status != "closed" || tk.Comments != 4 {
		t.Fatalf("auto-closed = %+v", tk)
	}

	// A ticket resolved before resolved_at existed (cleared by migration
	// 0060) starts a full wait instead of closing at once.
	old, _ := s.CreateTicket(ctx, Ticket{ProjectID: pid, UserID: uid, Title: "Old", Type: "bug", Priority: "normal"})
	if _, err := s.db.W.ExecContext(ctx, `UPDATE tickets SET status = 'resolved', resolved_at = NULL WHERE id = ?`, old); err != nil {
		t.Fatal(err)
	}
	if ids, err := s.CloseStaleResolved(ctx, time.Now().Add(-time.Hour), "C", "auto"); err != nil || len(ids) != 0 {
		t.Fatalf("legacy resolved ticket closed at once: %v %v", ids, err)
	}
	if tk, _ := s.GetTicket(ctx, old); tk.Status != "resolved" || tk.ResolvedAt == nil {
		t.Fatalf("legacy ticket = %+v", tk)
	}
}
