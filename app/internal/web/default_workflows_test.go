package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/repotools"
	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// TestNewProjectTicketWorkflows checks issue #74: a new project gets the
// shared Quick bug fix and Quick feature workflows (issue #122) mapped to bug
// and feature tickets, and a bug ticket is coded by the Coder, summarised by
// the Summarizer, committed, merged and closed with the summary as commit
// message and ticket note.
func TestNewProjectTicketWorkflows(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	if rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body)
	}
	projects, _ := e.store.ListProjects(ctx)
	if len(projects) != 1 {
		t.Fatalf("projects: %+v", projects)
	}
	pid := projects[0].ID
	trig, _ := e.store.TicketTriggers(ctx, pid)
	if trig["bug"].WorkflowName != seed.QuickBugfix().Name || trig["feature"].WorkflowName != seed.QuickFeature().Name || len(trig) != 2 {
		t.Fatalf("triggers: %+v", trig)
	}
	steps, _ := e.store.ListSteps(ctx, trig["bug"].WorkflowID)
	var kinds []string
	for _, st := range steps {
		kinds = append(kinds, st.Name+"/"+st.Kind)
	}
	if got := strings.Join(kinds, ","); got != "Code/agent,Summarize/agent,Commit/commit,Merge/merge,Close ticket/close_ticket" {
		t.Fatalf("steps: %s", got)
	}

	// Editing the project does not seed again.
	if rec := a.post("/projects/"+itoa(pid), url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("edit project: %d", rec.Code)
	}
	if wfs, _ := e.store.ListWorkflows(ctx, pid); len(wfs) != 2 { // the two global workflows (Update docs is internal, not listed)
		t.Fatalf("workflows after edit: %d", len(wfs))
	}

	const summary = "fix: stop checkout from failing on an empty cart\n\n- Checkout now returns early for an empty cart."
	var calls atomic.Int32
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch calls.Add(1) {
		case 1:
			if !strings.Contains(req.System, "minimal, production-quality code changes") {
				t.Errorf("the Code step does not use the Coder's prompt")
			}
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"cart.go","content":"package cart\n"}`)})
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "Changed cart.go.", StopReason: "end_turn"}, nil
		default:
			if !strings.Contains(req.System, "short, accurate summaries") {
				t.Errorf("the Summarize step does not use the Summarizer's prompt")
			}
			return llm.Result{Text: summary, StopReason: "end_turn"}, nil
		}
	}
	if rec := a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "project": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create user: %d", rec.Code)
	}
	u := e.userLogin("alice", userPassword)
	e.startEngine()
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Checkout broken"},
		"body": {"500 on an empty cart"}, "type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("submit: %d", rec.Code)
	}
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: trig["bug"].WorkflowID})
	if len(runs) != 1 {
		t.Fatalf("runs: %d", len(runs))
	}
	run := e.waitRun(runs[0].ID, store.RunSucceeded)
	if run.MergeCommit == "" {
		t.Fatal("no merge commit")
	}
	if b, err := e.srv.repos.Manager().ReadFile(pid, "main", "cart.go"); err != nil || string(b) != "package cart\n" {
		t.Fatalf("default branch: %q %v", b, err)
	}
	rs, _ := e.store.ListRunSteps(ctx, run.ID)
	if !strings.HasPrefix(rs[2].Prompt, summary) {
		t.Fatalf("commit message: %q", rs[2].Prompt)
	}
	tickets, _ := e.store.ListTickets(ctx, store.TicketFilter{ProjectID: pid})
	comments, _ := e.store.ListTicketComments(ctx, tickets[0].ID)
	if tickets[0].Status != "resolved" || len(comments) != 1 || !strings.HasPrefix(comments[0].Body, summary) {
		t.Fatalf("ticket %q, comments %+v", tickets[0].Status, comments)
	}

	// Issue #120: the ticket's commits are recorded, and the portal shows
	// the change in development, then in production after a promotion,
	// with short commit IDs only (no run, branch or workflow).
	tc, _ := e.store.TicketCommits(ctx, tickets[0].ID)
	// The merge fast-forwards, so the commit step's commit is the merge commit.
	if cs := tc[tickets[0].ID]; len(cs) != 1 || cs[0].Kind != store.TicketCommitChange || cs[0].Commit != run.MergeCommit {
		t.Fatalf("ticket commits: %+v", tc)
	}
	tpath := "/portal/tickets/" + itoa64(tickets[0].ID)
	page := u.get(tpath).Body.String()
	if !strings.Contains(page, "Change status") || !strings.Contains(page, "in development") || !strings.Contains(page, run.MergeCommit[:7]) ||
		strings.Contains(page, "run #") || strings.Contains(page, "agentflow/run-") || strings.Contains(page, "/runs/") || strings.Contains(page, trig["bug"].WorkflowName) {
		t.Fatalf("portal ticket page: %s", page)
	}
	if list := u.get("/portal?status=resolved").Body.String(); !strings.Contains(list, "in development") {
		t.Fatal("portal list has no change status")
	}
	if admin := a.get("/tickets/" + itoa64(tickets[0].ID)).Body.String(); !strings.Contains(admin, "/runs/"+itoa64(run.ID)) || !strings.Contains(admin, "/commits/"+run.MergeCommit) {
		t.Fatal("admin ticket page does not link the run and commit")
	}
	if _, err := e.srv.repos.Promote(ctx, pid, store.DefaultProdBranch); err != nil {
		t.Fatal(err)
	}
	if page := u.get(tpath).Body.String(); !strings.Contains(page, "in production") {
		t.Fatal("not in production after promotion")
	}
}
