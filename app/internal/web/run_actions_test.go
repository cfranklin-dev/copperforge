package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func TestApprovalUI(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "full-delivery") // "Implement" requires approval
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"x"}}).Header().Get("Location"))
	e.waitRun(id, store.RunAwaitingApproval)

	page := a.get("/runs/" + itoa(id)).Body.String()
	if !strings.Contains(page, "Approval required") || !strings.Contains(page, "sse-connect") {
		t.Fatal("approval prompt or live stream missing while paused")
	}
	// Issue #112: the refresh trigger sits on the never-swapped #run-live, so
	// replacing the panel (Approve, Cancel, its own refresh) cannot drop status
	// events; the panel itself carries no trigger.
	if live := liveOpenTag(t, page); !strings.Contains(live, `hx-trigger="sse:status"`) ||
		!strings.Contains(live, `hx-get="/runs/`+itoa(id)+`/panel"`) || !strings.Contains(live, `hx-target="#run-panel"`) ||
		!strings.Contains(live, `hx-disinherit="hx-target hx-swap"`) {
		t.Fatalf("#run-live lacks the refresh trigger: %s", live)
	}
	if strings.Contains(page, `id="run-panel" hx-`) {
		t.Fatal("#run-panel must not carry its own sse trigger (issue #112)")
	}
	req := postForm("/runs/"+itoa(id)+"/approve", url.Values{"csrf_token": {a.csrf}})
	req.Header.Set("HX-Request", "true")
	req.AddCookie(a.cookie)
	rec := e.do(req)
	if strings.Contains(rec.Body.String(), "sse:status") {
		t.Fatal("the swapped panel must not carry the sse trigger (issue #112)")
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="run-panel"`) || !strings.Contains(rec.Header().Get("HX-Trigger"), "approved") {
		t.Fatalf("approve: %d %v", rec.Code, rec.Header())
	}
	// Second gate (release notes) pauses again; reject it with a reason.
	e.waitRun(id, store.RunAwaitingApproval)
	req = postForm("/runs/"+itoa(id)+"/reject", url.Values{"csrf_token": {a.csrf}, "reason": {"not needed"}})
	req.Header.Set("HX-Request", "true")
	req.AddCookie(a.cookie)
	e.do(req)
	r := e.waitRun(id, store.RunCanceled)
	if !strings.Contains(r.Error, "not needed") {
		t.Fatalf("error = %q", r.Error)
	}
	// Stale action -> 409.
	if rec := a.post("/runs/"+itoa(id)+"/approve", nil); rec.Code != http.StatusConflict {
		t.Fatalf("stale approve: %d", rec.Code)
	}
	// Retry re-queues and redirects so the page reconnects the stream.
	rec = a.post("/runs/"+itoa(id)+"/retry", nil)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.waitRun(id, store.RunAwaitingApproval) // the rejected gate asks again
}

// liveOpenTag returns the opening tag of the page's #run-live element.
func liveOpenTag(t *testing.T, page string) string {
	t.Helper()
	i := strings.Index(page, `<div id="run-live"`)
	if i < 0 {
		t.Fatal("no #run-live")
	}
	j := strings.Index(page[i:], ">")
	return page[i : i+j+1]
}
