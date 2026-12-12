package web

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/config"
)

var testUpdaterToken = strings.Repeat("u", 40)

func withUpdater(c *config.Config) { c.UpdaterToken = testUpdaterToken }

func updaterCall(e *testEnv, method, path, token string, body any) *httptest.ResponseRecorder {
	var req *http.Request
	if body != nil {
		b, _ := json.Marshal(body)
		req = httptest.NewRequest(method, path, strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	if token != "" {
		req.Header.Set(updaterHeader, token)
	}
	return e.do(req)
}

func pollAction(t *testing.T, e *testEnv) map[string]string {
	t.Helper()
	rec := updaterCall(e, http.MethodGet, "/updater/poll", testUpdaterToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("poll: %d", rec.Code)
	}
	var out map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

// TestUpdateFlow covers issue #129: Check for updates hands the host
// updater a check, its report shows the new commits, Update and restart
// hands it the confirmed commit once, and its progress and result show on
// the card; the updater API needs its token and validates every report.
func TestUpdateFlow(t *testing.T) {
	e := newTestEnv(t, withPassword, withUpdater)
	a := e.authed()
	head, remote := strings.Repeat("a", 40), strings.Repeat("b", 40)

	if rec := updaterCall(e, http.MethodGet, "/updater/poll", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := updaterCall(e, http.MethodGet, "/updater/poll", strings.Repeat("x", 40), nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if got := pollAction(t, e); got["action"] != "none" {
		t.Fatalf("idle poll: %v", got)
	}
	if body := a.get("/settings").Body.String(); !strings.Contains(body, "updater connected") || !strings.Contains(body, ">Update Copperforge<") {
		t.Fatal("settings card does not show the connected updater")
	}
	// A report with nothing in progress is refused.
	if rec := updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, map[string]any{"phase": "done", "head": remote}); rec.Code != http.StatusConflict {
		t.Fatalf("unsolicited report: %d", rec.Code)
	}

	if rec := a.post("/settings/update/check", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Checking for updates") ||
		!strings.Contains(rec.Body.String(), `hx-trigger="every 2s"`) {
		t.Fatalf("check: %d %s", rec.Code, rec.Body)
	}
	if got := pollAction(t, e); got["action"] != "check" {
		t.Fatalf("check poll: %v", got)
	}
	if got := pollAction(t, e); got["action"] != "none" {
		t.Fatalf("a check is handed out once: %v", got)
	}
	if rec := updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, map[string]any{"phase": "checked", "head": "not-a-sha"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid report: %d", rec.Code)
	}
	rec := updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, map[string]any{"phase": "checked", "branch": "main", "head": head, "remote": remote,
		"commits": []map[string]string{{"hash": remote, "subject": "feat: <script>alert(1)</script>"}}, "dirty": []string{"docker/compose.yaml"}})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("checked report: %d %s", rec.Code, rec.Body)
	}
	card := a.get("/settings/update").Body.String()
	if !strings.Contains(card, "1 new commit(s)") || strings.Contains(card, "<script>alert") || !strings.Contains(card, "&lt;script&gt;") ||
		!strings.Contains(card, "docker/compose.yaml") || !strings.Contains(card, `name="target" value="`+remote+`"`) {
		t.Fatalf("card after check: %s", card)
	}

	// The confirmed commit must be the one shown.
	if rec := a.post("/settings/update/apply", url.Values{"target": {strings.Repeat("c", 40)}, "confirm": {"yes"}}); !strings.Contains(rec.Body.String(), "Check for updates again") {
		t.Fatal("a different target was accepted")
	}
	if rec := a.post("/settings/update/apply", url.Values{"target": {remote}}); !strings.Contains(rec.Body.String(), "Confirm the update") {
		t.Fatal("an unconfirmed update was accepted")
	}
	if rec := a.post("/settings/update/apply", url.Values{"target": {remote}, "confirm": {"yes"}}); !strings.Contains(rec.Body.String(), "Updating to") {
		t.Fatalf("apply: %s", rec.Body)
	}
	if got := pollAction(t, e); got["action"] != "update" || got["target"] != remote {
		t.Fatalf("update poll: %v", got)
	}
	if got := pollAction(t, e); got["action"] != "none" {
		t.Fatalf("an update is handed out once: %v", got)
	}
	updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, map[string]any{"phase": "progress", "log": "Step 1/9 : FROM golang\n"})
	if card := a.get("/settings/update").Body.String(); !strings.Contains(card, "Step 1/9") {
		t.Fatal("progress not shown")
	}
	if rec := updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, map[string]any{"phase": "done", "head": remote, "log": "Copperforge is back.\n"}); rec.Code != http.StatusNoContent {
		t.Fatalf("done: %d", rec.Code)
	}
	if card := a.get("/settings/update").Body.String(); !strings.Contains(card, "Updated to <code>bbbbbbb") || strings.Contains(card, "hx-trigger") {
		t.Fatalf("card after the update: %s", card)
	}
}

// Without AGENTFLOW_UPDATER_TOKEN the card explains the setup and the
// updater API refuses everything.
func TestUpdateNotConfigured(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if body := a.get("/settings").Body.String(); !strings.Contains(body, "not set up") || !strings.Contains(body, "AGENTFLOW_UPDATER_TOKEN") {
		t.Fatal("card does not explain the setup")
	}
	if rec := updaterCall(e, http.MethodGet, "/updater/poll", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("poll without a configured token: %d", rec.Code)
	}
}

func report(t *testing.T, e *testEnv, body map[string]any) {
	t.Helper()
	if rec := updaterCall(e, http.MethodPost, "/updater/report", testUpdaterToken, body); rec.Code != http.StatusNoContent {
		t.Fatalf("report %v: %d %s", body["phase"], rec.Code, rec.Body)
	}
}

// A build that fails after the checkout moved can be retried: the next
// check finds no new commits but offers a rebuild of the checkout.
func TestUpdateRetryAfterFailedBuild(t *testing.T) {
	e := newTestEnv(t, withPassword, withUpdater)
	a := e.authed()
	old, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pollAction(t, e)
	a.post("/settings/update/check", nil)
	pollAction(t, e)
	report(t, e, map[string]any{"phase": "checked", "branch": "main", "head": old, "remote": next,
		"commits": []map[string]string{{"hash": next, "subject": "feat: x"}}})
	a.post("/settings/update/apply", url.Values{"target": {next}, "confirm": {"yes"}})
	pollAction(t, e)
	report(t, e, map[string]any{"phase": "failed", "error": "docker compose exited with status 1", "log": "--- FAIL: TestX\n"})
	if card := a.get("/settings/update").Body.String(); !strings.Contains(card, "docker compose exited") || !strings.Contains(card, "--- FAIL: TestX") {
		t.Fatalf("failure not shown: %s", card)
	}

	// The checkout is now at next, the image still at old.
	a.post("/settings/update/check", nil)
	pollAction(t, e)
	report(t, e, map[string]any{"phase": "checked", "branch": "main", "head": next, "remote": next})
	card := a.get("/settings/update").Body.String()
	if !strings.Contains(card, "Rebuild and restart") || !strings.Contains(card, `name="target" value="`+next+`"`) {
		t.Fatalf("no rebuild offered: %s", card)
	}
	if rec := a.post("/settings/update/apply", url.Values{"target": {next}, "confirm": {"yes"}}); !strings.Contains(rec.Body.String(), "Updating to") {
		t.Fatalf("rebuild: %s", rec.Body)
	}
	if got := pollAction(t, e); got["action"] != "update" || got["target"] != next {
		t.Fatalf("rebuild poll: %v", got)
	}
	report(t, e, map[string]any{"phase": "done", "head": next})
	a.post("/settings/update/check", nil)
	pollAction(t, e)
	report(t, e, map[string]any{"phase": "checked", "branch": "main", "head": next, "remote": next})
	if card := a.get("/settings/update").Body.String(); !strings.Contains(card, "is up to date") || strings.Contains(card, "Rebuild and restart") {
		t.Fatalf("after the rebuild: %s", card)
	}
}

// Requests are refused while the updater does not poll, so the card never
// waits for nobody.
func TestUpdateNeedsRunningUpdater(t *testing.T) {
	e := newTestEnv(t, withPassword, withUpdater)
	a := e.authed()
	if body := a.get("/settings").Body.String(); !strings.Contains(body, "updater not running") {
		t.Fatal("card does not say the updater is not running")
	}
	rec := a.post("/settings/update/check", nil)
	if !strings.Contains(rec.Body.String(), "is not running") || strings.Contains(rec.Body.String(), "Checking for updates") {
		t.Fatalf("check without an updater: %s", rec.Body)
	}
}
