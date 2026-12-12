package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/config"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

func TestSettingsSaveAndKeyNeverRendered(t *testing.T) {
	e := newTestEnv(t, withPassword)
	cookie, csrf := e.login()
	const key = "sk-ant-api03-secret-value-1234567890" // pragma: allowlist secret

	req := postForm("/settings", url.Values{
		"csrf_token": {csrf}, "default_model": {"claude-sonnet-5-5"}, "api_key": {key}, "fallbacks": {"on"},
	})
	req.AddCookie(cookie)
	if rec := e.do(req); rec.Code != http.StatusSeeOther {
		t.Fatalf("save status %d: %s", rec.Code, rec.Body)
	}
	if got, _ := e.srv.APIKey(t.Context()); got != key {
		t.Fatalf("stored key = %q", got)
	}
	if m := e.srv.defaultModel(t.Context()); m != "claude-sonnet-5-5" {
		t.Fatalf("default model = %q", m)
	}

	req = mustGet("/settings")
	req.AddCookie(cookie)
	rec := e.do(req)
	if strings.Contains(rec.Body.String(), key) || strings.Contains(rec.Body.String(), "1234567890") {
		t.Fatal("API key rendered back into HTML")
	}
	if !strings.Contains(rec.Body.String(), "stored in database") {
		t.Fatal("key source not shown")
	}

	// Invalid model rejected.
	req = postForm("/settings", url.Values{"csrf_token": {csrf}, "default_model": {"gpt-4"}})
	req.AddCookie(cookie)
	if rec := e.do(req); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid model status %d", rec.Code)
	}
}

func TestEnvKeyWins(t *testing.T) {
	e := newTestEnv(t, func(c *config.Config) { c.AnthropicAPIKey = "sk-env" })
	_ = e.store.SetSetting(t.Context(), store.SettingAPIKey, "sk-stored")
	if got, _ := e.srv.APIKey(t.Context()); got != "sk-env" {
		t.Fatalf("got %q", got)
	}
}

func TestConnectionTestCachesModels(t *testing.T) {
	e := newTestEnv(t, withPassword)
	cookie, csrf := e.login()
	e.fake.Models = []llm.Model{{ID: "claude-zeta-1", DisplayName: "Zeta"}}

	req := postForm("/settings/test", nil)
	req.Header.Set("X-CSRF-Token", csrf)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(cookie)
	rec := e.do(req)
	if !strings.Contains(rec.Body.String(), "1 models available") {
		t.Fatalf("body: %s", rec.Body)
	}
	if m := llm.Lookup(e.srv.catalog(t.Context()), "claude-zeta-1"); m.DisplayName != "Zeta" {
		t.Fatal("model cache not used by catalog")
	}

	e.fake.ModelErr = errors.New("boom")
	req = postForm("/settings/test", nil)
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	if rec := e.do(req); !strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("error not shown: %s", rec.Body)
	}
}
