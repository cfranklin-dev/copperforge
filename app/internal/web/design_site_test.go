package web

import (
	"bytes"
	"context"
	"encoding/hex"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

const siteOutput = "Two pages.\n\n```html file=index.html\n<!DOCTYPE html><link rel=\"stylesheet\" href=\"styles.css\"><a href=\"about.html\">About</a>\n```\n\n" +
	"```css file=styles.css\nbody{color:teal}\n```\n\n```html file=about.html\n<!DOCTYPE html><h1>About</h1>\n```\n"

// TestDesignSite covers multi-file design prototypes served as a small
// sandboxed website (issue #68): the run page frames and links the site,
// its files are served without a session but only with a valid token, and
// each response is sandboxed and limited to the site's own files.
func TestDesignSite(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	_, wf := setupWorkflow(t, e, a, "design-first")
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: siteOutput, StopReason: "end_turn", ServedModel: req.Model.ID}, nil
	}
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"A shop"}}).Header().Get("Location"))
	e.waitRun(id, store.RunAwaitingApproval)

	page := a.get("/runs/" + itoa(id)).Body.String()
	m := regexp.MustCompile(`<iframe class="preview-frame" src="(/design/[0-9]+-[0-9]+-[0-9a-f]{32}/)"`).FindStringSubmatch(page)
	if m == nil || !strings.Contains(page, "3 files") || !strings.Contains(page, m[1]+"styles.css") {
		t.Fatalf("run page does not frame the design site")
	}
	base := m[1]

	// No session needed: the sandboxed page's asset requests carry no cookie.
	rec := e.get(base)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `href="about.html"`) {
		t.Fatalf("index: %d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	csp := h.Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "sandbox allow-scripts;") || strings.Contains(csp, "allow-same-origin") ||
		!strings.Contains(csp, "style-src 'unsafe-inline' http://example.com"+base+";") || !strings.Contains(csp, "connect-src 'none'") ||
		!strings.Contains(csp, "frame-ancestors 'self'") {
		t.Errorf("site CSP %q", csp)
	}
	if h.Get("Cross-Origin-Resource-Policy") != "" {
		t.Error("CORP would block the sandboxed page's own assets")
	}
	if h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("site headers %v", h)
	}
	if rec := e.get(base + "styles.css"); rec.Code != http.StatusOK || rec.Body.String() != "body{color:teal}" ||
		!strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("stylesheet: %d %q %s", rec.Code, rec.Body, rec.Header().Get("Content-Type"))
	}
	if rec := e.get(base + "about.html"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h1>About</h1>") {
		t.Errorf("about page: %d", rec.Code)
	}

	// Revalidation (issue #85): files carry an ETag and answer 304.
	tag := rec.Header().Get("ETag")
	if tag == "" || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("index validators: %v", rec.Header())
	}
	if rec := getIfNoneMatch(e, base, tag); rec.Code != http.StatusNotModified || rec.Body.Len() != 0 || rec.Header().Get("ETag") != tag {
		t.Fatalf("revalidate: %d %v", rec.Code, rec.Header())
	}
	if rec := getIfNoneMatch(e, base+"styles.css", tag); rec.Code != http.StatusOK || rec.Header().Get("ETag") == tag {
		t.Errorf("another file's tag: %d %q", rec.Code, rec.Header().Get("ETag"))
	}

	// Valid tokens for a step that has not succeeded, or for a step that is
	// not in the run, are refused too.
	steps, _ := e.store.ListRunSteps(t.Context(), id)
	for _, st := range steps {
		if st.Status == store.StepSucceeded {
			continue
		}
		u, _ := e.srv.designSiteURL(t.Context(), id, st.ID)
		if rec := e.get(u); rec.Code != http.StatusNotFound {
			t.Errorf("step %q (%s): %d", st.Name, st.Status, rec.Code)
		}
	}
	u, _ := e.srv.designSiteURL(t.Context(), id+1, steps[0].ID)
	if rec := e.get(u); rec.Code != http.StatusNotFound {
		t.Errorf("step under another run: %d", rec.Code)
	}

	// Unknown files, path tricks and forged or altered tokens are refused.
	forged := regexp.MustCompile(`[0-9a-f]{32}`).ReplaceAllString(base, strings.Repeat("0", 32))
	other := strings.Replace(base, "/design/"+itoa(id)+"-", "/design/"+itoa(id+1)+"-", 1)
	for _, p := range []string{base + "missing.css", base + "../index.html", base + "x.exe", forged, other, "/design/abc/"} {
		if rec := e.get(p); rec.Code == http.StatusOK {
			t.Errorf("%s served", p)
		}
	}
}

// TestDesignKeyCached checks that the design link key is read from the
// settings once and then served from memory (issue #84).
func TestDesignKeyCached(t *testing.T) {
	e := newTestEnv(t)
	ctx := t.Context()
	first, err := e.srv.designKey(ctx)
	if err != nil || len(first) != 32 {
		t.Fatalf("key %x %v", first, err)
	}
	stored, _, _ := e.store.GetSetting(ctx, settingDesignKey)
	if stored != hex.EncodeToString(first) {
		t.Fatalf("stored %q, key %x", stored, first)
	}
	// A later change to the setting is not re-read.
	if err := e.store.SetSetting(ctx, settingDesignKey, strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
	if again, _ := e.srv.designKey(ctx); !bytes.Equal(again, first) {
		t.Fatalf("key re-read from settings: %x", again)
	}
}

// TestSiteCacheBounds checks the design site LRU's entry and size limits.
func TestSiteCacheBounds(t *testing.T) {
	var c siteCache
	for i := int64(1); i <= siteCacheEntries+5; i++ {
		c.put(siteEntry{key: siteKey{1, i}, ok: true, size: 10})
	}
	if _, ok := c.get(siteKey{1, 1}); ok {
		t.Fatal("oldest entry not evicted")
	}
	if _, ok := c.get(siteKey{1, siteCacheEntries + 5}); !ok {
		t.Fatal("newest entry missing")
	}
	c.put(siteEntry{key: siteKey{2, 1}, size: siteCacheBytes + 1})
	if _, ok := c.get(siteKey{2, 1}); ok {
		t.Fatal("oversized entry cached")
	}
	c.put(siteEntry{key: siteKey{3, 1}, size: siteCacheBytes - 5})
	if c.ll.Len() != 1 || c.size != siteCacheBytes-5 {
		t.Fatalf("size bound: %d entries, %d bytes", c.ll.Len(), c.size)
	}
}
