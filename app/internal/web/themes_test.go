package web

import (
	"bytes"
	"context"
	"io/fs"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
	"copperforge/internal/theme"
)

// TestThemeVariables: app.css draws only with the variables a theme sets. A
// rule with a literal colour would keep Copperforge's colours under every
// theme.
func TestThemeVariables(t *testing.T) {
	b, err := embedded.ReadFile("static/css/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/|url\("[^"]*"\)`).ReplaceAllString(string(b), "")
	themed := map[string]bool{}
	for _, m := range regexp.MustCompile(`--damn-([a-z0-9-]+):`).FindAllStringSubmatch(theme.Builtins[0].CSS(), -1) {
		themed[m[1]] = true
	}
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`--damn-([a-z0-9-]+): *([^;]+);`).FindAllStringSubmatch(css, -1) {
		defined[m[1]] = true
		if strings.HasPrefix(m[2], "#") && !themed[m[1]] {
			t.Errorf("--damn-%s is a colour that themes do not set (theme.CSS)", m[1])
		}
	}
	for v := range themed {
		if !defined[v] {
			t.Errorf("themes set --damn-%s, which app.css does not have", v)
		}
	}
	for _, m := range regexp.MustCompile(`var\(--([a-z0-9-]+)`).FindAllStringSubmatch(css, -1) {
		if n, ok := strings.CutPrefix(m[1], "damn-"); m[1] != "tip" && (!ok || !defined[n]) {
			t.Errorf("var(--%s) is not defined", m[1])
		}
	}
	for _, line := range strings.Split(css, "\n") {
		// The terminal and design previews keep their own colours; the
		// backdrop is translucent.
		if strings.Contains(line, "terminal") || strings.Contains(line, "xterm") || strings.Contains(line, ".preview-frame") ||
			strings.Contains(line, "::backdrop") || strings.HasPrefix(strings.TrimSpace(line), "--damn-") {
			continue
		}
		if regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b[^{]*[;}]|rgba?\(`).MatchString(line) {
			t.Errorf("a rule has a literal colour: %s", line)
		}
	}
}

// TestUnusedCSS: every class app.css styles is used by a template, the Go
// code or a script.
func TestUnusedCSS(t *testing.T) {
	var used strings.Builder
	for _, root := range []string{"templates", "static/js"} {
		err := fs.WalkDir(embedded, root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			b, err := embedded.ReadFile(p)
			used.Write(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	b, _ := embedded.ReadFile("static/css/app.css")
	css := regexp.MustCompile(`(?s)/\*.*?\*/|url\("[^"]*"\)|\{[^{}]*\}`).ReplaceAllString(string(b), "")
	for _, m := range regexp.MustCompile(`\.([a-zA-Z][a-zA-Z0-9_-]*)`).FindAllStringSubmatch(css, -1) {
		// Composed (s-{{.}}) and set by htmx or xterm.js.
		if regexp.MustCompile(`^(s|t|p|diff)-|^htmx-|^xterm`).MatchString(m[1]) || m[1] == "above" {
			continue
		}
		if !regexp.MustCompile(`\b` + regexp.QuoteMeta(m[1]) + `\b`).MatchString(used.String()) {
			t.Errorf("no template uses .%s", m[1])
		}
	}
}

// importTheme posts a theme file as the Settings form does.
func (a *authed) importTheme(data string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", a.csrf)
	w, _ := mw.CreateFormFile("file", "t.json")
	_, _ = w.Write([]byte(data))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/settings/themes", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

func TestThemes(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	link := regexp.MustCompile(`/themes/[^"]+`)
	if body := a.get("/").Body.String(); link.MatchString(body) {
		t.Fatal("a theme before one was chosen")
	}
	if f := flashOf(a.post("/theme", url.Values{"theme": {"ember"}})); !strings.HasPrefix(f, "ok|") {
		t.Fatalf("choose: %q", f)
	}
	body := a.get("/settings").Body.String()
	href := link.FindString(body)
	if !strings.HasPrefix(href, "/themes/ember.css?v=") || !strings.Contains(body, `content="#000d06"`) || !strings.Contains(body, `value="ember" checked`) {
		t.Fatalf("theme link %q", href)
	}
	rec := a.get(href)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") ||
		!strings.Contains(rec.Body.String(), "--damn-accent: #c26e5b;") {
		t.Fatalf("stylesheet: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	if body := e.get("/login").Body.String(); link.MatchString(body) {
		t.Error("the login page is nobody's")
	}
	if f := flashOf(a.post("/theme", url.Values{"theme": {"nope"}})); !strings.HasPrefix(f, "error|") {
		t.Errorf("unknown theme: %q", f)
	}

	// Import, choose, replace, delete.
	own := strings.Replace(string(a.get("/settings/themes/ember/export").Body.Bytes()), `"Ember"`, `"My <b>dusk</b>"`, 1)
	for data, want := range map[string]string{"": "not a theme file", "body{}": "not a theme file", string(theme.Builtins[1].JSON()): "built-in theme"} {
		if f := flashOf(a.importTheme(data)); !strings.HasPrefix(f, "error|") || !strings.Contains(f, want) {
			t.Errorf("import of %.10q: %q", data, f)
		}
	}
	if f := flashOf(a.importTheme(own)); !strings.Contains(f, "imported") || !strings.HasPrefix(f, "ok|") {
		t.Fatalf("import: %q", f)
	}
	list, _ := e.store.ListThemes(ctx)
	if len(list) != 1 {
		t.Fatalf("themes: %+v", list)
	}
	key := list[0].Key()

	// Portal users choose too, only their own, and manage nothing.
	uid, err := e.store.CreateUser(ctx, store.User{Username: "pat"}, "hash")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.CreateSession(ctx, store.Session{IDHash: hashToken("pat-token"), CSRFToken: "c", UserID: uid, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	u := &authed{e: e, cookie: &http.Cookie{Name: sessionCookie, Value: "pat-token"}, csrf: "c"}
	if body := u.get("/portal/theme").Body.String(); !strings.Contains(body, "My &lt;b&gt;dusk") || strings.Contains(body, "My <b>") {
		t.Errorf("portal picker: %s", body)
	}
	u.post("/theme", url.Values{"theme": {key}})
	if h := link.FindString(u.get("/portal").Body.String()); !strings.HasPrefix(h, "/themes/"+key) || u.get(h).Code != http.StatusOK {
		t.Errorf("portal theme: %q", h)
	}
	if h := link.FindString(a.get("/").Body.String()); !strings.HasPrefix(h, "/themes/ember") {
		t.Errorf("the administrator's theme changed: %q", h)
	}
	for _, p := range []string{"/settings/themes", "/settings/themes/" + key + "/delete"} {
		if rec := u.post(p, nil); rec.Code != http.StatusForbidden {
			t.Errorf("portal user on %s: %d", p, rec.Code)
		}
	}
	before := link.FindString(u.get("/portal").Body.String())
	if f := flashOf(a.importTheme(strings.Replace(own, "#c26e5b", "#d27e6b", 1))); !strings.Contains(f, "replaced") {
		t.Errorf("replace: %q", f)
	}
	if after := link.FindString(u.get("/portal").Body.String()); after == before || !strings.HasPrefix(after, "/themes/"+key) {
		t.Errorf("a replaced theme needs a new address: %q", after)
	}
	a.post("/settings/themes/"+key+"/delete", nil)
	if h := link.FindString(u.get("/portal").Body.String()); h != "" {
		t.Errorf("a deleted theme is still used: %q", h)
	}
	if rec := a.get("/settings/themes/" + key + "/export"); rec.Code != http.StatusNotFound {
		t.Errorf("export of a deleted theme: %d", rec.Code)
	}
}
