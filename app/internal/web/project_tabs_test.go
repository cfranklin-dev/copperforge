package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestProjectTabs covers the tabbed project page (issue #31).
func TestProjectTabs(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/projects/" + itoa(p.ID)

	// Every tab renders with the tab bar and marks itself current.
	for path, label := range map[string]string{
		"": "Info &amp; Status", "/tickets": "Tickets", "/workflows": "Workflows", "/git": "Git configuration", "/logs": "Logs",
	} {
		rec := a.get(base + path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `<nav class="tabs"`) || !strings.Contains(body, `href="`+base+path+`" aria-current="page">`+label+`</a>`) {
			t.Errorf("%s: tab %q not current", path, label)
		}
	}

	// Before any run: no agents at work, no last change; the workflow is idle.
	info := a.get(base).Body.String()
	if !strings.Contains(info, "No agent is working on this project right now.") || !strings.Contains(info, "No run of this project has succeeded yet.") {
		t.Fatal("info tab: unexpected state before runs")
	}
	if !strings.Contains(info, "Agents in this project's workflows: Implementer, Planner, Reviewer.") {
		t.Fatal("info tab does not list the project's agents")
	}
	if !strings.Contains(info, `<p class="small agents-roster">`) {
		t.Fatal("agents roster line lost its spacing class (issue #72)")
	}
	if body := a.get(base + "/workflows").Body.String(); !strings.Contains(body, "Deliver") || !strings.Contains(body, "idle") {
		t.Fatal("workflows tab: workflow or idle status missing")
	}

	// A successful run becomes the last major change and shows in the logs.
	e.fake.Respond = nil
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"Add a search box"}}).Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	info = a.get(base).Body.String()
	if !strings.Contains(info, `href="/runs/`+itoa(id)+`">Run #`+itoa(id)+`</a>`) || !strings.Contains(info, "Task: Add a search box") ||
		!strings.Contains(info, "From step") {
		t.Fatalf("info tab: last change missing: %s", info[strings.Index(info, "last-change"):])
	}
	if body := a.get(base + "/workflows").Body.String(); !strings.Contains(body, `href="/runs/`+itoa(id)+`"`) || !strings.Contains(body, "s-succeeded") {
		t.Fatal("workflows tab: last run status missing")
	}
	logs := a.get(base + "/logs").Body.String()
	if !strings.Contains(logs, "run.created") || !strings.Contains(logs, "run.succeeded") {
		t.Fatal("logs tab misses the project's events")
	}
	if !strings.Contains(logs, "Recent runs") || !strings.Contains(logs, "Add a search box") {
		t.Fatal("logs tab misses recent runs")
	}
	if body := a.get(base + "/logs?level=warn").Body.String(); strings.Contains(body, "run.created") {
		t.Fatal("logs level filter not applied")
	}
	if rec := a.get(base + "/logs?level=bogus"); rec.Code != http.StatusOK {
		t.Fatalf("bogus level: %d", rec.Code)
	}

	// Another project's events stay off this project's log.
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Other", DefaultBranch: "main"})
	_ = e.store.AddProjectEvent(ctx, other, "info", "project.saved", "Other saved")
	if strings.Contains(a.get(base+"/logs").Body.String(), "Other saved") {
		t.Fatal("logs tab shows another project's events")
	}
	if !strings.Contains(a.get("/projects/"+itoa(other)+"/logs").Body.String(), "Other saved") {
		t.Fatal("project event missing from its own log")
	}

	// Ticket summary on the info tab.
	_, _ = e.store.CreateTicket(ctx, store.Ticket{ProjectID: p.ID, Title: "T", Type: "bug", Priority: "low"})
	if body := a.get(base).Body.String(); !strings.Contains(body, "1 open") {
		t.Fatal("info tab ticket summary missing")
	}

	if rec := a.get("/projects/999/logs"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown project: %d", rec.Code)
	}
}

// TestProjectTabsAgentsAtWork shows a paused run's current step and agent.
func TestProjectTabsAgentsAtWork(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "full-delivery")
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", nil).Header().Get("Location"))
	e.waitRun(id, store.RunAwaitingApproval)
	info := a.get("/projects/" + itoa(p.ID)).Body.String()
	i := strings.Index(info, `id="agents-at-work"`)
	if i < 0 {
		t.Fatal("no agents-at-work section")
	}
	section := info[i : strings.Index(info[i:], "</section>")+i]
	if !strings.Contains(section, "s-awaiting_approval") || !strings.Contains(section, "on step") || !strings.Contains(section, "run #"+itoa(id)) {
		t.Fatalf("agents at work: %s", section)
	}
	if body := a.get("/projects/" + itoa(p.ID) + "/workflows").Body.String(); !strings.Contains(body, "s-awaiting_approval") {
		t.Fatal("workflows tab does not show the paused run")
	}
}

// TestPlanTabRemoved: the project Plan tab and its routes are gone (issue
// #119), and a plan conversation left from before cannot be opened or
// continued on the chat page, where it would get write and setup tools.
func TestPlanTabRemoved(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	p, _ := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/projects/" + itoa(p.ID)
	if body := a.get(base).Body.String(); strings.Contains(body, `href="`+base+`/plan"`) {
		t.Error("tab bar still links the Plan tab")
	}
	if rec := a.get(base + "/plan"); rec.Code != http.StatusNotFound {
		t.Errorf("GET /plan: %d", rec.Code)
	}
	for _, path := range []string{"/plan", "/plan/new", "/plan/form"} {
		if rec := a.post(base+path, url.Values{"message": {"hi"}}); rec.Code != http.StatusNotFound && rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s: %d", path, rec.Code)
		}
	}

	res, err := e.store.DB().W.ExecContext(ctx, `INSERT INTO chats (project_id, model, kind, created_at, updated_at)
		VALUES (?, 'claude-haiku-5-5', 'plan', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if rec := a.get("/chat/" + itoa(id)); rec.Code != http.StatusNotFound {
		t.Errorf("GET /chat/<plan chat>: %d", rec.Code)
	}
	rec := a.post("/chat", url.Values{"model": {"claude-haiku-5-5"}, "project_id": {""}, "chat_id": {itoa(id)}, "message": {"hi"}})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("POST /chat into a plan chat: %d %s", rec.Code, rec.Body.String())
	}
	if msgs, _ := e.store.ListChatMessages(ctx, id); len(msgs) != 0 {
		t.Errorf("plan chat got messages: %+v", msgs)
	}
}
