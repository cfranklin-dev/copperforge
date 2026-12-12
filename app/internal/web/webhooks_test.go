package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func hookReq(path, body string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func sign(token, body string) string {
	m := hmac.New(sha256.New, []byte(token))
	m.Write([]byte(body))
	return hex.EncodeToString(m.Sum(nil))
}

func TestWebhookTriggers(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "plan-implement-review")
	path := "/hooks/workflows/" + itoa(wf.ID)
	tok := wf.WebhookToken
	jsonCT := map[string]string{"Content-Type": "application/json", "X-AgentFlow-Token": tok}

	// Disabled by default (but credentials are checked first).
	if rec := e.do(hookReq(path, `{"input":"x"}`, jsonCT)); rec.Code != http.StatusForbidden {
		t.Fatalf("disabled: %d", rec.Code)
	}
	if rec := e.do(hookReq(path, `{"input":"x"}`, map[string]string{"X-AgentFlow-Token": "wrong"})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	// Enable through the UI.
	req := postForm("/workflows/"+itoa(wf.ID)+"/webhook/toggle", nil)
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(a.cookie)
	if rec := e.do(req); !strings.Contains(rec.Body.String(), "enabled") {
		t.Fatalf("toggle: %s", rec.Body)
	}

	rec := e.do(hookReq(path, `{"input":"Fix login"}`, jsonCT))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("token header: %d %s", rec.Code, rec.Body)
	}
	var resp webhookResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	run, err := e.store.GetRun(t.Context(), resp.RunID)
	if err != nil || run.Input != "Fix login" || run.Trigger != "webhook" || !strings.HasSuffix(resp.URL, "/runs/"+itoa(resp.RunID)) {
		t.Fatalf("run: %+v %v %+v", run, err, resp)
	}

	// Bearer + plain text body.
	rec = e.do(hookReq(path, "nightly dependency audit", map[string]string{"Authorization": "Bearer " + tok, "Content-Type": "text/plain"}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("bearer: %d", rec.Code)
	}

	// GitHub-style HMAC signature with a push payload.
	push := `{"ref":"refs/heads/main","compare":"https://gh/compare","repository":{"full_name":"org/shop"},
		"pusher":{"name":"dev"},"commits":[{"id":"0123456789abcdef","message":"Add cart\n\nlong body","author":{"name":"Dev"}}]}`
	rec = e.do(hookReq(path, push, map[string]string{"X-GitHub-Event": "push", "X-Hub-Signature-256": "sha256=" + sign(tok, push), "Content-Type": "application/json"}))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("github push: %d %s", rec.Code, rec.Body)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	run, _ = e.store.GetRun(t.Context(), resp.RunID)
	for _, want := range []string{"Push to org/shop (main) by dev", "0123456789 Add cart", "Compare: https://gh/compare"} {
		if !strings.Contains(run.Input, want) {
			t.Errorf("push input missing %q:\n%s", want, run.Input)
		}
	}

	// Forgejo signature, closed issue is ignored; ping answers pong.
	closed := `{"action":"closed","issue":{"number":3,"title":"x"},"repository":{"full_name":"org/shop"}}`
	rec = e.do(hookReq(path, closed, map[string]string{"X-Forgejo-Event": "issues", "X-Forgejo-Signature": sign(tok, closed), "Content-Type": "application/json"}))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "ignored") {
		t.Fatalf("closed issue: %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(hookReq(path, `{}`, map[string]string{"X-Gitea-Event": "ping", "X-Gitea-Signature": sign(tok, "{}")})); !strings.Contains(rec.Body.String(), "pong") {
		t.Fatalf("ping: %s", rec.Body)
	}
	// A tampered body fails signature verification.
	if rec := e.do(hookReq(path, push+" ", map[string]string{"X-Hub-Signature-256": "sha256=" + sign(tok, push)})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered: %d", rec.Code)
	}

	// Queue cap: the engine is not running, so runs accumulate.
	for i := 0; i < store.MaxQueuedPerWorkflow; i++ {
		e.do(hookReq(path, `{"input":"y"}`, jsonCT))
	}
	if rec := e.do(hookReq(path, `{"input":"z"}`, jsonCT)); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("queue cap: %d", rec.Code)
	}
	if rec := e.do(hookReq("/hooks/workflows/99999", `{}`, jsonCT)); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown workflow: %d", rec.Code)
	}

	// Rotation invalidates the old token.
	req = postForm("/workflows/"+itoa(wf.ID)+"/webhook/rotate", nil)
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	e.do(req)
	if rec := e.do(hookReq(path, `{"input":"x"}`, jsonCT)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: %d", rec.Code)
	}
	if n, _ := e.store.CountQueuedRuns(t.Context(), wf.ID); n != store.MaxQueuedPerWorkflow {
		t.Fatalf("queued = %d", n)
	}
}

func TestWebhookInputIssue(t *testing.T) {
	in, skip := webhookInput("issues", "application/json", []byte(`{"action":"opened","issue":{"number":7,"title":"Crash on save","body":"Steps...","html_url":"https://x/7"},"repository":{"full_name":"o/r"}}`))
	if skip != "" || !strings.Contains(in, "Issue #7 in o/r: Crash on save") || !strings.Contains(in, "Steps...") {
		t.Fatalf("got %q skip %q", in, skip)
	}
}
