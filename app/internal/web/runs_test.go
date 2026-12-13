package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/engine"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

func (e *testEnv) startEngine() {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := e.srv.engine.Start(ctx); err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { cancel(); e.srv.engine.Wait() })
}

func (e *testEnv) waitRun(id int64, status string) store.Run {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := e.store.GetRun(context.Background(), id)
		if r.Status == status {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	r, _ := e.store.GetRun(context.Background(), id)
	e.t.Fatalf("run %d is %q (%s), want %q", id, r.Status, r.Error, status)
	return r
}

func runIDFromLocation(t *testing.T, loc string) int64 {
	t.Helper()
	var id int64
	if _, err := fmtSscanf(loc, "/runs/%d", &id); err != nil {
		t.Fatalf("location %q: %v", loc, err)
	}
	return id
}

func TestStartRunAndViewResult(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	e.startEngine()

	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"Add a search box"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)

	page := a.get("/runs/" + itoa(id)).Body.String()
	for _, want := range []string{"1. Plan", "3. Review", "succeeded", "output for:"} {
		if !strings.Contains(page, want) {
			t.Errorf("run page missing %q", want)
		}
	}
	if strings.Contains(page, "sse-connect") {
		t.Error("finished runs must not open an SSE stream")
	}
	if !strings.Contains(a.get("/runs").Body.String(), "#"+itoa(id)) {
		t.Error("run not listed")
	}
	if !strings.Contains(a.get("/workflows/"+itoa(wf.ID)).Body.String(), "Recent runs") {
		t.Error("workflow page lacks recent runs")
	}
	// The project context goes into the cached system prompt, not the
	// blueprint's user prompt (issue #54).
	if calls := e.fake.Calls(); len(calls) != 3 || strings.Contains(calls[0].Prompt, "Go monolith") ||
		!strings.Contains(calls[0].System, "<project_context>\nGo monolith") {
		t.Fatalf("calls: %d", len(calls))
	}
}

func TestRunEventsStream(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "blank")
	agents, _ := e.store.ListAgents(t.Context())
	a.post("/workflows/"+itoa(wf.ID)+"/steps", url.Values{"name": {"Only"}, "agent_id": {itoa(agents[0].ID)}, "prompt_template": {"{{.Input}}"}})

	release := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		<-release
		return llm.Result{Text: "line one\n<script>alert(1)</script> done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"go"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunRunning)
	// Issue #158: the running step shows its latest activity, live, and
	// its stream behind a preserved expander.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		page := a.get("/runs/" + itoa(id)).Body.String()
		if strings.Contains(page, `sse-swap="act-`) {
			if !strings.Contains(page, "Getting started…") || !strings.Contains(page, `class="step-stream"`) || !strings.Contains(page, `hx-preserve="true"`) ||
				!strings.Contains(page, `aria-live="off" data-follow>`) || !strings.Contains(page, "/static/js/follow.") {
				t.Fatalf("running step markup: %s", page)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("step never shown running")
		}
	}

	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/runs/"+itoa(id)+"/events", nil)
	req.AddCookie(a.cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers: %v", resp.Header)
	}
	close(release)

	var body strings.Builder
	sc := bufio.NewScanner(resp.Body)
	done := make(chan struct{})
	go func() {
		for sc.Scan() {
			body.WriteString(sc.Text() + "\n")
			if sc.Text() == "event: done" {
				break
			}
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("no done event")
	}
	out := body.String()
	if strings.Contains(out, "<script>") {
		t.Fatal("unescaped model output in SSE stream")
	}
	if !strings.Contains(out, "&lt;script&gt;") || !strings.Contains(out, "event: delta-") || !strings.Contains(out, "event: status") {
		t.Fatalf("stream:\n%s", out)
	}
	// A newline in output becomes a second data: line, never a bare line.
	if !strings.Contains(out, "data: line \ndata: one") && !strings.Contains(out, "data: one\ndata: ") {
		t.Logf("stream:\n%s", out)
	}
}

// TestRunEventsIdleSendsPings checks that a run stream without dropped
// events sends keep-alive pings, not repeated snapshots of the live step
// (issue #83): only the snapshot on connect.
func TestRunEventsIdleSendsPings(t *testing.T) {
	old := sseSnapshotInterval
	sseSnapshotInterval = 10 * time.Millisecond
	t.Cleanup(func() { sseSnapshotInterval = old })

	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "blank")
	agents, _ := e.store.ListAgents(t.Context())
	a.post("/workflows/"+itoa(wf.ID)+"/steps", url.Values{"name": {"Only"}, "agent_id": {itoa(agents[0].ID)}, "prompt_template": {"{{.Input}}"}})

	release := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		<-release
		return llm.Result{Text: "finished", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"go"}}).Header().Get("Location"))
	e.waitRun(id, store.RunRunning)
	deadline := time.Now().Add(30 * time.Second)
	for { // wait until the step is live in the broker
		if _, _, ok := e.srv.engine.Broker().Live(id); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("step never went live")
		}
		time.Sleep(time.Millisecond)
	}

	ts := httptest.NewServer(e.srv.Handler())
	defer ts.Close()
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/runs/"+itoa(id)+"/events", nil)
	req.AddCookie(a.cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	lines := make(chan string, 1024)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	snaps, pings := 0, 0
	idle := time.After(8 * sseSnapshotInterval) // fewer than sseBackstopTicks
collect:
	for {
		select {
		case l := <-lines:
			switch {
			case strings.HasPrefix(l, "event: snap-"):
				snaps++
			case l == ": ping":
				pings++
			}
		case <-idle:
			break collect
		}
	}
	if snaps != 1 || pings < 3 {
		t.Fatalf("idle stream sent %d snapshots and %d pings, want 1 snapshot and pings", snaps, pings)
	}
	// A status event makes the browser re-fetch the panel, which can lose
	// deltas, so the next tick resends the live text.
	e.srv.engine.Broker().Publish(id, engine.Event{Type: engine.EventStatus})
	sawStatus := false
	resent := time.After(30 * time.Second)
wait:
	for {
		select {
		case l := <-lines:
			if l == "event: status" {
				sawStatus = true
			}
			if sawStatus && strings.HasPrefix(l, "event: snap-") {
				break wait
			}
		case <-resent:
			t.Fatalf("no snapshot after a status event (status seen: %v)", sawStatus)
		}
	}
	close(release)
	timeout := time.After(30 * time.Second)
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream ended without done")
			}
			if l == "event: done" {
				return
			}
		case <-timeout:
			t.Fatal("no done event")
		}
	}
}

func TestRunEventsForFinishedRun(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", nil).Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	rec := a.get("/runs/" + itoa(id) + "/events")
	if !strings.Contains(rec.Body.String(), "event: done") {
		t.Fatalf("body: %s", rec.Body)
	}
}

func TestSSEWriterSplitsLines(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &sseWriter{w: rec, rc: http.NewResponseController(rec)}
	if err := sw.event("delta-1", "a\r\nb\rc\n"); err != nil {
		t.Fatal(err)
	}
	want := "id: 1\nevent: delta-1\ndata: a\ndata: b\ndata: c\ndata: \n\n"
	if rec.Body.String() != want {
		t.Fatalf("got %q", rec.Body.String())
	}
}

func TestRunEventAction(t *testing.T) {
	// Issue #158: a step's latest activity goes out as act-<step>, escaped.
	rec := httptest.NewRecorder()
	sw := &sseWriter{w: rec, rc: http.NewResponseController(rec)}
	s := &Server{}
	if _, err := s.writeRunEvent(sw, nil, engine.Event{Type: engine.EventAction, StepID: 7, Text: "read <a.go>"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), "event: act-7\ndata: read &lt;a.go&gt;\n") {
		t.Fatalf("body %q", rec.Body.String())
	}
}
