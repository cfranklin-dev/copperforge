package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// authed wraps a logged-in client for concise handler tests.
type authed struct {
	e      *testEnv
	cookie *http.Cookie
	csrf   string
}

func (e *testEnv) authed() *authed {
	c, csrf := e.login()
	return &authed{e: e, cookie: c, csrf: csrf}
}

func (a *authed) get(path string) *httptestRecorder {
	req := mustGet(path)
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

func (a *authed) post(path string, v url.Values) *httptestRecorder {
	if v == nil {
		v = url.Values{}
	}
	v.Set("csrf_token", a.csrf)
	req := postForm(path, v)
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

func TestProjectLifecycle(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()

	if rec := a.post("/projects", url.Values{"name": {""}, "default_branch": {"main"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "Name is required") {
		t.Fatalf("validation: %d", rec.Code)
	}
	if rec := a.post("/projects", url.Values{"name": {"X"}, "default_branch": {"main"}, "repo_url": {"javascript:alert(1)"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad repo url accepted: %d", rec.Code)
	}
	rec := a.post("/projects", url.Values{"name": {"Shop <API>"}, "default_branch": {"main"}, "repo_url": {"git@git.example.com:org/shop.git"}, "context": {"Uses Go"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	loc := rec.Header().Get("Location")
	page := a.get(loc).Body.String()
	if !strings.Contains(page, "Shop &lt;API&gt;") || strings.Contains(page, "Shop <API>") {
		t.Fatal("project name not escaped/rendered")
	}
	if rec := a.post("/projects", url.Values{"name": {"shop <api>"}, "default_branch": {"main"}}); !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatal("duplicate name not reported")
	}
	if rec := a.post(loc, url.Values{"name": {"Shop"}, "default_branch": {"develop"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("update: %d", rec.Code)
	}
	a.post("/projects/columns", url.Values{"column": {"branch"}}) // not a standard column
	if !strings.Contains(a.get("/projects").Body.String(), "develop") {
		t.Fatal("update not shown in list")
	}
	if rec := a.post(loc+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := a.get(loc); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete: %d", rec.Code)
	}
}
