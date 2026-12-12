package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestEventActors covers issue #96: events from an administrator's requests
// name them (built-in or user), automatic events name nobody, and the
// activity log and the project Logs tab show and filter by actor.
func TestEventActors(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed() // the built-in administrator
	ctx := t.Context()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")

	// A second administrator acts too.
	if rec := a.post("/users", url.Values{"username": {"dana"}, "display_name": {"Dana Admin"}, "password": {"correct horse battery"},
		"admin": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create admin: %d %s", rec.Code, rec.Body)
	}
	dana := e.adminLogin("dana", "correct horse battery", "/")
	if rec := dana.post("/workflows/"+itoa(wf.ID)+"/webhook/toggle", nil); rec.Code != http.StatusOK {
		t.Fatalf("toggle: %d", rec.Code)
	}
	a.post("/workflows/"+itoa(wf.ID)+"/webhook/rotate", nil)
	// An automatic event.
	_ = e.store.AddProjectEvent(context.Background(), p.ID, "info", "test.auto", "engine did something")

	evs, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: p.ID})
	actorOf := map[string]store.Event{}
	for _, ev := range evs {
		if _, seen := actorOf[ev.Kind]; !seen {
			actorOf[ev.Kind] = ev
		}
	}
	if ev := actorOf["webhook.toggled"]; ev.ActorID == 0 || ev.Actor != "Dana Admin" {
		t.Fatalf("toggle actor %+v", ev)
	}
	if ev := actorOf["webhook.rotated"]; ev.ActorID != 0 || ev.Actor != store.BuiltinAdminName {
		t.Fatalf("rotate actor %+v", ev)
	}
	if ev := actorOf["test.auto"]; ev.ActorID != 0 || ev.Actor != "" {
		t.Fatalf("automatic actor %+v", ev)
	}
	danaID := actorOf["webhook.toggled"].ActorID
	login, _ := e.store.ListEvents(ctx, store.EventFilter{Actor: "user:" + itoa(danaID)})
	found := false
	for _, ev := range login {
		found = found || ev.Kind == "auth.login"
	}
	if !found {
		t.Error("the admin user's login is not attributed to them")
	}

	// Filters.
	only := func(f store.EventFilter) []string {
		evs, _ := e.store.ListEvents(ctx, f)
		var kinds []string
		for _, ev := range evs {
			kinds = append(kinds, ev.Kind)
		}
		return kinds
	}
	if k := strings.Join(only(store.EventFilter{ProjectID: p.ID, Actor: "user:" + itoa(danaID)}), ","); k != "webhook.toggled" {
		t.Fatalf("user filter %q", k)
	}
	if k := strings.Join(only(store.EventFilter{ProjectID: p.ID, Actor: store.ActorSystem}), ","); k != "test.auto" {
		t.Fatalf("system filter %q", k)
	}
	if k := only(store.EventFilter{ProjectID: p.ID, Actor: store.ActorBuiltinAdmin}); len(k) == 0 || strings.Contains(strings.Join(k, ","), "toggled") {
		t.Fatalf("built-in filter %q", k)
	}

	page := a.get("/activity?actor=user:" + itoa(danaID)).Body.String()
	if !strings.Contains(page, "Dana Admin") || strings.Contains(page, "Webhook token rotated") || !strings.Contains(page, `value="user:`+itoa(danaID)+`" selected`) {
		t.Fatalf("activity filter page wrong")
	}
	logs := a.get("/projects/" + itoa(p.ID) + "/logs").Body.String()
	for _, want := range []string{"Dana Admin", "Administrator", ">automatic<", "Acted by"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs tab missing %q", want)
		}
	}
	if logs := a.get("/projects/" + itoa(p.ID) + "/logs?actor=system").Body.String(); strings.Contains(logs, "Webhook token rotated") || !strings.Contains(logs, "engine did something") {
		t.Error("logs tab actor filter not applied")
	}

	// Settings changes and deletions are attributed too.
	if rec := dana.post("/settings", url.Values{"default_model": {"claude-opus-5-5"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("settings: %d", rec.Code)
	}
	doomed, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Doomed"}, nil)
	if rec := dana.post("/workflows/"+itoa(doomed)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	for _, kind := range []string{"settings.updated", "workflow.deleted"} {
		evs, _ := e.store.ListEvents(ctx, store.EventFilter{Actor: "user:" + itoa(danaID)})
		ok := false
		for _, ev := range evs {
			ok = ok || ev.Kind == kind
		}
		if !ok {
			t.Errorf("%s not attributed to the acting administrator", kind)
		}
	}

	// Approvals and rejections through the run page are attributed, while
	// the steps the engine then runs are automatic.
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Gatekeeper", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	gated, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: p.ID, Name: "Gated"}, []store.Step{
		{Name: "Ship", AgentID: aid, PromptTemplate: "ship", RequiresApproval: true}})
	e.startEngine()
	runID, _ := e.store.CreateRun(ctx, gated, "manual", "x")
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunAwaitingApproval)
	if rec := dana.post("/runs/"+itoa(runID)+"/approve", nil); rec.Code != http.StatusSeeOther && rec.Code != http.StatusOK {
		t.Fatalf("approve: %d", rec.Code)
	}
	e.waitRun(runID, store.RunSucceeded)
	runEvs, _ := e.store.ListEvents(ctx, store.EventFilter{RunID: runID})
	for _, ev := range runEvs {
		switch ev.Kind {
		case "run.approved":
			if ev.Actor != "Dana Admin" {
				t.Errorf("approval actor %q", ev.Actor)
			}
		case "run.succeeded", "run.started":
			if ev.Actor != "" {
				t.Errorf("%s actor %q, want automatic", ev.Kind, ev.Actor)
			}
		}
	}
}
