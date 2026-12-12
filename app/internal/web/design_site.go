package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"copperforge/internal/preview"
	"copperforge/internal/store"
)

// Design sites (issue #68): a step's multi-file prototype served as a small
// static website at /design/<token>/, so a design can have several pages
// and shared stylesheets or scripts, and can be linked and shared.
//
// The page is sandboxed (opaque origin), so the browser sends no session
// cookie with the requests for its pages and assets. The address carries
// the credential instead: the token names the run and step plus an HMAC
// over them with a key kept in the database, so it cannot be guessed or
// forged, and anyone holding the link can open the design and nothing else.

// settingDesignKey holds the hex HMAC key for design site links.
const settingDesignKey = "design_site_key"

// designKey returns the design link key, creating it on first use.
func (s *Server) designKey(ctx context.Context) ([]byte, error) {
	// The key never changes once created, so it is read once and kept in
	// memory: every design site and dev server request checks a token
	// (issue #84).
	s.designKeyMu.Lock()
	defer s.designKeyMu.Unlock()
	if s.designKeyVal != nil {
		return s.designKeyVal, nil
	}
	key, err := s.loadDesignKey(ctx)
	if err != nil {
		return nil, err
	}
	s.designKeyVal = key
	return key, nil
}

func (s *Server) loadDesignKey(ctx context.Context) ([]byte, error) {
	v, ok, err := s.store.GetSetting(ctx, settingDesignKey)
	if err != nil {
		return nil, err
	}
	if !ok || len(v) < 64 {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		v = hex.EncodeToString(b)
		if err := s.store.SetSetting(ctx, settingDesignKey, v); err != nil {
			return nil, err
		}
	}
	return hex.DecodeString(v)
}

func designMAC(key []byte, runID, stepID int64) string {
	m := hmac.New(sha256.New, key)
	fmt.Fprintf(m, "design-site:%d:%d", runID, stepID)
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// designSiteURL returns the path of a step's design site, ending in "/".
func (s *Server) designSiteURL(ctx context.Context, runID, stepID int64) (string, error) {
	key, err := s.designKey(ctx)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/design/%d-%d-%s/", runID, stepID, designMAC(key, runID, stepID)), nil
}

// parseDesignToken checks a token and returns its run and step.
func (s *Server) parseDesignToken(ctx context.Context, tok string) (int64, int64, bool) {
	parts := strings.Split(tok, "-")
	if len(parts) != 3 {
		return 0, 0, false
	}
	runID, err1 := strconv.ParseInt(parts[0], 10, 64)
	stepID, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || runID <= 0 || stepID <= 0 {
		return 0, 0, false
	}
	key, err := s.designKey(ctx)
	if err != nil {
		return 0, 0, false
	}
	if !hmac.Equal([]byte(parts[2]), []byte(designMAC(key, runID, stepID))) {
		return 0, 0, false
	}
	return runID, stepID, true
}

// designSitePolicy is previewPolicy widened to the site's own files: pages,
// styles, scripts and images may load from the site's path and nowhere
// else, and nothing may connect anywhere.
func designSitePolicy(base string) string {
	return "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline' " + base + "; style-src 'unsafe-inline' " + base +
		"; img-src data: blob: " + base + "; font-src data:; media-src data: blob:; connect-src 'none'; form-action 'none'; base-uri 'none'; frame-ancestors 'self'"
}

// handleDesignSite serves one file of a design site. It needs no session:
// the token in the path is the credential (see above). The step's site is
// parsed once (stepSite) and its files carry an ETag: they never change
// once the step succeeded, so reloads revalidate with a 304 (issue #85).
func (s *Server) handleDesignSite(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tok := r.PathValue("token")
	runID, stepID, ok := s.parseDesignToken(ctx, tok)
	if !ok {
		http.NotFound(w, r)
		return
	}
	file := r.PathValue("file")
	if file == "" {
		file = preview.Index
	}
	file = preview.CleanPath(file)
	if file == "" {
		http.NotFound(w, r)
		return
	}
	// The step must still exist (its run may have been deleted) and have
	// succeeded; only then is its output, or the cached site, used.
	status, err := s.store.RunStepStatus(ctx, runID, stepID)
	if err != nil || status != store.StepSucceeded {
		http.NotFound(w, r)
		return
	}
	site, cached := s.sites.get(siteKey{runID, stepID})
	if !cached {
		status, output, err := s.store.GetRunStepOutput(ctx, runID, stepID)
		if err != nil || status != store.StepSucceeded {
			http.NotFound(w, r)
			return
		}
		site = s.stepSite(runID, stepID, output)
	}
	body, found := site.site[file]
	if !site.ok || !found {
		http.NotFound(w, r)
		return
	}
	etag := fmt.Sprintf(`"%d-%d:%s"`, runID, stepID, file)
	h := w.Header()
	// The source must be the origin the browser sees: the configured
	// base URL, else the forwarded or request host (as for webhooks).
	h.Set("Content-Security-Policy", designSitePolicy(s.baseURL(r)+"/design/"+tok+"/"))
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Type", preview.ContentType(file))
	h.Set("Cache-Control", "no-cache")
	h.Set("ETag", etag)
	h.Set("Referrer-Policy", "no-referrer") // keep the token out of Referer headers
	// No Cross-Origin-Resource-Policy: the page's origin is opaque, so
	// "same-origin" would block its own stylesheets and scripts.
	h.Set("Cross-Origin-Opener-Policy", "unsafe-none") // see handleStepPreview
	h.Set("X-Robots-Tag", "noindex")
	if etagMatches(r, etag) {
		notModified(w)
		return
	}
	_, _ = w.Write([]byte(body))
}
