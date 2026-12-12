package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/store"
)

type hookSink struct {
	mu     sync.Mutex
	bodies []string
	srv    *httptest.Server
}

func newHookSink(t *testing.T) *hookSink {
	h := &hookSink{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.bodies = append(h.bodies, string(b))
		h.mu.Unlock()
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *hookSink) wait(t *testing.T, n int) []string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		got := append([]string(nil), h.bodies...)
		h.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("received fewer than %d notifications", n)
	return nil
}

// TestNotificationSettings covers issue #91: the global target is write-only
// and validated, a project can override or silence it, and a finished run
// sends a payload with link, workflow, project and status but no run input.
func TestNotificationSettings(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	sink := newHookSink(t)
	secretURL := sink.srv.URL + "/hooks/secret-path"

	for _, bad := range []url.Values{
		{"kind": {"webhook"}, "url": {"ftp://x"}, "event.run.failed": {"on"}},
		{"kind": {"webhook"}, "url": {secretURL}},                                                   // no events
		{"kind": {"gotify"}, "url": {"https://gotify.example"}, "event.run.failed": {"on"}},         // no token
		{"kind": {"carrier-pigeon"}, "url": {"https://x.example"}, "event.run.failed": {"on"}},      // bad kind
		{"kind": {"webhook"}, "url": {"https://u:p@x.example"}, "event.run.failed": {"on"}},         // credentials; pragma: allowlist secret
		{"kind": {"webhook"}, "url": {secretURL}, "event.run.failed": {"on"}, "base_url": {"nope"}}, // bad link address
	} {
		if rec := a.post("/settings/notifications", bad); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v: status %d", bad, rec.Code)
		}
	}
	rec := a.post("/settings/notifications", url.Values{"kind": {"webhook"}, "url": {secretURL}, "token": {"tok-123"},
		"event.run.succeeded": {"on"}, "event.run.failed": {"on"}, "base_url": {"https://cf.example/"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "saved") {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	page := a.get("/settings").Body.String()
	if strings.Contains(page, "secret-path") || strings.Contains(page, "tok-123") {
		t.Fatal("settings page shows the notification URL or token")
	}
	if !strings.Contains(page, "Run notifications") || !strings.Contains(page, "https://cf.example") {
		t.Fatal("settings page lacks the notification form")
	}
	// Saving again with blank secrets keeps them.
	a.post("/settings/notifications", url.Values{"kind": {"webhook"}, "event.run.succeeded": {"on"}, "event.run.failed": {"on"},
		"base_url": {"https://cf.example"}})
	if tg, err := e.store.GetNotifyTarget(t.Context(), 0); err != nil || tg.URL != secretURL || tg.Token != "tok-123" {
		t.Fatalf("secrets not kept: %+v %v", tg, err)
	}

	// The saved token never follows a new address or service.
	for _, change := range []url.Values{
		{"kind": {"webhook"}, "url": {"https://attacker.example/hook"}, "event.run.failed": {"on"}},
		{"kind": {"ntfy"}, "event.run.failed": {"on"}},
	} {
		if rec := a.post("/settings/notifications", change); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Enter the token again") {
			t.Fatalf("%v: status %d", change, rec.Code)
		}
	}
	if tg, _ := e.store.GetNotifyTarget(t.Context(), 0); tg.URL != secretURL || tg.Kind != "webhook" {
		t.Fatalf("target changed: %+v", tg)
	}

	// Test button.
	if rec := a.post("/settings/notifications/test", nil); !strings.Contains(rec.Body.String(), "Test notification sent") {
		t.Fatalf("test: %s", rec.Body)
	}
	sink.wait(t, 1)

	// A succeeded run notifies, without its input.
	e.startEngine()
	rec = a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"TOP-SECRET-INPUT"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	bodies := sink.wait(t, 2)
	var got map[string]any
	if err := json.Unmarshal([]byte(bodies[1]), &got); err != nil {
		t.Fatal(err)
	}
	if got["event"] != "run.succeeded" || got["run_url"] != "https://cf.example/runs/"+itoa(id) || got["project"] != p.Name ||
		got["workflow"] != wf.Name || got["trigger"] != "manual" {
		t.Fatalf("payload %s", bodies[1])
	}
	if strings.Contains(bodies[1], "TOP-SECRET-INPUT") || strings.Contains(bodies[1], "output for") {
		t.Fatalf("payload leaks run content: %s", bodies[1])
	}

	// Project override: off silences, global resumes.
	tab := "/projects/" + itoa(p.ID) + "/workflows"
	if page := a.get(tab).Body.String(); !strings.Contains(page, `id="notify-project"`) || strings.Contains(page, "secret-path") {
		t.Fatal("workflows tab: notification form missing or leaks the URL")
	}
	if rec := a.post("/projects/"+itoa(p.ID)+"/notifications", url.Values{"mode": {"off"}}); rec.Code != http.StatusOK {
		t.Fatalf("off: %d", rec.Code)
	}
	if _, ok, _ := e.store.ResolveNotifyTarget(t.Context(), p.ID); ok {
		t.Fatal("project still notified after off")
	}
	if rec := a.post("/projects/"+itoa(p.ID)+"/notifications", url.Values{"mode": {"custom"}, "kind": {"ntfy"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("custom without URL: %d", rec.Code)
	}
	if rec := a.post("/projects/"+itoa(p.ID)+"/notifications", url.Values{"mode": {"custom"}, "kind": {"ntfy"}, "url": {"https://ntfy.example/t"},
		"event.run.awaiting_approval": {"on"}}); rec.Code != http.StatusOK {
		t.Fatalf("custom: %d %s", rec.Code, rec.Body)
	}
	if tg, ok, _ := e.store.ResolveNotifyTarget(t.Context(), p.ID); !ok || tg.Kind != "ntfy" || tg.Wants("run.failed") {
		t.Fatalf("custom target %+v", tg)
	}
	a.post("/projects/"+itoa(p.ID)+"/notifications", url.Values{"mode": {"global"}})
	if tg, ok, _ := e.store.ResolveNotifyTarget(t.Context(), p.ID); !ok || tg.ProjectID != 0 {
		t.Fatalf("back to global: %+v", tg)
	}

	// Clearing turns notifications off.
	a.post("/settings/notifications", url.Values{"clear": {"on"}})
	if _, ok, _ := e.store.ResolveNotifyTarget(t.Context(), p.ID); ok {
		t.Fatal("cleared target still resolves")
	}
}
