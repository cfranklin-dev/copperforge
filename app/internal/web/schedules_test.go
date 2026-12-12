package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
)

// TestWorkflowSchedule covers the schedule panel of issue #90: validation,
// saving each picker mode with fixed variables, next run shown, pause,
// resume and removal.
func TestWorkflowSchedule(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	ctx := t.Context()
	if _, err := e.store.CreateVariable(ctx, store.Variable{WorkflowID: wf.ID, Name: "mode", Default: "quick", Choices: []string{"quick", "full"}}); err != nil {
		t.Fatal(err)
	}
	base := "/workflows/" + itoa(wf.ID)

	page := a.get(base).Body.String()
	if !strings.Contains(page, `id="schedule-panel"`) || !strings.Contains(page, "Add a schedule") {
		t.Fatal("workflow page has no schedule panel")
	}

	for _, bad := range []url.Values{
		{"mode": {"every"}, "hours": {"0"}},
		{"mode": {"daily"}, "at": {"25:00"}},
		{"mode": {"cron"}, "cron": {"* * *"}},
		{"mode": {"daily"}, "at": {"03:00"}, "var.mode": {"nope"}},
		{"mode": {"daily"}, "at": {"03:00"}, "var.ghost": {"x"}},
	} {
		if rec := a.post(base+"/schedule", bad); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v: status %d", bad, rec.Code)
		}
	}
	if _, err := e.store.GetSchedule(ctx, wf.ID); err == nil {
		t.Fatal("invalid form saved a schedule")
	}

	rec := a.post(base+"/schedule", url.Values{"mode": {"daily"}, "at": {"02:30"}, "input": {"Nightly audit"}, "var.mode": {"full"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "daily at 02:30 UTC") {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	sch, err := e.store.GetSchedule(ctx, wf.ID)
	if err != nil || sch.Spec != "daily 02:30" || sch.Input != "Nightly audit" || sch.Variables["mode"] != "full" || !sch.Enabled || sch.NextRunAt == nil {
		t.Fatalf("saved: %+v %v", sch, err)
	}
	if n := sch.NextRunAt; n.Hour() != 2 || n.Minute() != 30 || !n.After(time.Now()) || n.After(time.Now().Add(24*time.Hour)) {
		t.Fatalf("next run %v", n)
	}
	if page := a.get(base).Body.String(); !strings.Contains(page, sch.NextRunAt.Format("2006-01-02 15:04:05 UTC")) {
		t.Error("workflow page does not show the next run")
	}

	// Cron and interval modes.
	if rec := a.post(base+"/schedule", url.Values{"mode": {"cron"}, "cron": {"0  9 * * 1-5"}}); rec.Code != http.StatusOK {
		t.Fatalf("cron: %d %s", rec.Code, rec.Body)
	}
	if sch, _ = e.store.GetSchedule(ctx, wf.ID); sch.Spec != "0 9 * * 1-5" {
		t.Fatalf("cron spec %q", sch.Spec)
	}
	if rec := a.post(base+"/schedule", url.Values{"mode": {"every"}, "hours": {"6"}}); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), "every 6 hours") {
		t.Fatalf("every: %d", rec.Code)
	}

	// Pause clears the next run; saving while paused keeps it paused; resume.
	if rec := a.post(base+"/schedule/toggle", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "paused") {
		t.Fatalf("pause: %d", rec.Code)
	}
	if sch, _ = e.store.GetSchedule(ctx, wf.ID); sch.Enabled || sch.NextRunAt != nil {
		t.Fatalf("paused: %+v", sch)
	}
	a.post(base+"/schedule", url.Values{"mode": {"every"}, "hours": {"3"}})
	if sch, _ = e.store.GetSchedule(ctx, wf.ID); sch.Enabled || sch.Spec != "every 3h" {
		t.Fatalf("save while paused: %+v", sch)
	}
	a.post(base+"/schedule/toggle", nil)
	if sch, _ = e.store.GetSchedule(ctx, wf.ID); !sch.Enabled || sch.NextRunAt == nil {
		t.Fatalf("resumed: %+v", sch)
	}
	evs, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: wf.ProjectID})
	var kinds []string
	for _, ev := range evs {
		kinds = append(kinds, ev.Kind)
	}
	if !strings.Contains(strings.Join(kinds, ","), "schedule.saved") || !strings.Contains(strings.Join(kinds, ","), "schedule.toggled") {
		t.Errorf("schedule events missing: %v", kinds)
	}

	if rec := a.post(base+"/schedule/delete", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, err := e.store.GetSchedule(ctx, wf.ID); err == nil {
		t.Fatal("schedule not removed")
	}
}
