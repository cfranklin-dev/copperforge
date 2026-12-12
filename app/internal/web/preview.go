package web

import (
	"net/http"

	"copperforge/internal/preview"
	"copperforge/internal/store"
)

// previewPolicy is the Content-Security-Policy of a design preview (issue
// #46). The prototype is untrusted model output served from the app's
// origin, so the sandbox directive gives it an opaque origin (no cookies, no
// same-origin requests) even when it is opened in its own tab, where an
// iframe sandbox attribute would not apply. It may run inline styles and
// scripts but load nothing, submit nothing, open no windows and navigate no
// other frame; only Copperforge pages may frame it.
const previewPolicy = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
	"img-src data: blob:; font-src data:; media-src data: blob:; form-action 'none'; base-uri 'none'; frame-ancestors 'self'"

// handleStepPreview serves the web page prototype in a succeeded step's
// output for the run page's preview frame and its "open in a new tab" link.
func (s *Server) handleStepPreview(w http.ResponseWriter, r *http.Request) {
	runID, ok1 := pathID(r, "id")
	stepID, ok2 := pathID(r, "sid")
	if !ok1 || !ok2 {
		s.notFound(w, r)
		return
	}
	status, output, err := s.store.GetRunStepOutput(r.Context(), runID, stepID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if status != store.StepSucceeded {
		s.notFound(w, r)
		return
	}
	doc, ok := preview.Extract(output)
	if !ok {
		s.notFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Security-Policy", previewPolicy)
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	// Browsers refuse a sandboxed top-level document whose
	// Cross-Origin-Opener-Policy is not unsafe-none, which would break
	// "Open in new tab". The document has an opaque origin and is opened
	// with noopener, so there is nothing for the policy to protect.
	h.Set("Cross-Origin-Opener-Policy", "unsafe-none")
	_, _ = w.Write([]byte(doc))
}
