package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

const designOutput = "Rationale: one card.\n\n```html\n<!DOCTYPE html>\n<html><head><style>h1{color:red}</style></head>" +
	"<body><h1>Shop</h1><script>document.title='x'</script></body></html>\n```\n"

// TestDesignFirstWorkflow runs the design-first blueprint (issue #46): the
// Designer's prototype is previewed in a sandboxed frame while the next step
// waits for approval, and rejecting stops the run.
func TestDesignFirstWorkflow(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "design-first")
	if wf.StepCount != 3 {
		t.Fatalf("blueprint steps = %d", wf.StepCount)
	}
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: designOutput, StopReason: "end_turn", ServedModel: req.Model.ID}, nil
	}
	e.startEngine()
	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"A storefront"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunAwaitingApproval)
	if calls := e.fake.Calls(); len(calls) != 1 {
		t.Fatalf("design call: %+v", calls)
	}

	steps, _ := e.store.ListRunSteps(t.Context(), id)
	design := steps[0]
	src := "/runs/" + itoa(id) + "/steps/" + itoa(design.ID) + "/preview"
	page := a.get("/runs/" + itoa(id)).Body.String()
	for _, want := range []string{`<iframe class="preview-frame" src="` + src + `" sandbox="allow-scripts"`, `target="_blank"`,
		`hx-boost="false"`, "(and any design preview)", "Approve &amp; continue"} {
		if !strings.Contains(page, want) {
			t.Errorf("run page missing %q", want)
		}
	}
	if strings.Contains(page, "<h1>Shop</h1>") {
		t.Error("prototype HTML inlined unescaped into the run page")
	}

	rec = a.get(src)
	h := rec.Header()
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "<!DOCTYPE html>") || strings.Contains(rec.Body.String(), "Rationale") {
		t.Fatalf("preview: %d %s", rec.Code, rec.Body)
	}
	csp := h.Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "sandbox allow-scripts;") || strings.Contains(csp, "allow-same-origin") ||
		!strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "frame-ancestors 'self'") {
		t.Errorf("preview CSP %q", csp)
	}
	if h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Cross-Origin-Opener-Policy") != "unsafe-none" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		t.Errorf("preview headers %v", h)
	}
	// The preview needs a session like every admin page.
	if rec := e.get(src); rec.Code == http.StatusOK {
		t.Error("preview served without a session")
	}
	// Steps without a prototype, or not succeeded, have no preview.
	if rec := a.get("/runs/" + itoa(id) + "/steps/" + itoa(steps[1].ID) + "/preview"); rec.Code != http.StatusNotFound {
		t.Errorf("pending step preview: %d", rec.Code)
	}
	if rec := a.get("/runs/999/steps/" + itoa(design.ID) + "/preview"); rec.Code != http.StatusNotFound {
		t.Errorf("wrong run: %d", rec.Code)
	}

	// Rejecting the design stops the run before Implement.
	if rec := a.post("/runs/"+itoa(id)+"/reject", url.Values{"reason": {"too plain"}}); rec.Code >= 400 {
		t.Fatalf("reject: %d", rec.Code)
	}
	e.waitRun(id, store.RunCanceled)
	if len(e.fake.Calls()) != 1 {
		t.Fatal("rejected design still ran later steps")
	}
}
