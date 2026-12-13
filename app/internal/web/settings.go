package web

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"copperforge/internal/backup"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// APIKey resolves the Anthropic API key: the environment wins over a key
// stored on the Settings page.
func (s *Server) APIKey(ctx context.Context) (string, error) {
	if s.cfg.AnthropicAPIKey != "" {
		return s.cfg.AnthropicAPIKey, nil
	}
	v, _, err := s.store.GetSetting(ctx, store.SettingAPIKey)
	return v, err
}

// catalog returns the model list: built-ins merged with the cached Models API result.
func (s *Server) catalog(ctx context.Context) []llm.Model {
	var discovered []llm.Model
	if v, ok, err := s.store.GetSetting(ctx, store.SettingModelsCache); err == nil && ok {
		_ = json.Unmarshal([]byte(v), &discovered)
	}
	return llm.Catalog(discovered)
}

func (s *Server) defaultModel(ctx context.Context) string {
	if v, ok, err := s.store.GetSetting(ctx, store.SettingDefaultModel); err == nil && ok && v != "" {
		return v
	}
	return llm.DefaultModel
}

func (s *Server) fallbacksEnabled(ctx context.Context) bool {
	v, ok, err := s.store.GetSetting(ctx, store.SettingFallbacks)
	if err != nil || !ok {
		return true // on by default
	}
	return v == "true"
}

type settingsData struct {
	KeySource    string // env | stored | none
	DefaultModel string
	Fallbacks    bool
	Models       []llm.Model
	Error        string

	Forgejo      forgejoSettingsView // issue #27
	ForgejoError string

	Balance      balanceView // issue #67
	BalanceError string

	Notify notifyView // issue #91

	TechPrefs techPrefsView // issue #184

	Deployments bool // issue #111

	Cloudflare cloudflareSettingsView // issue #142

	NodeURL     string // issue #126: the node connection URL setting ("" = derived)
	NodeDerived string // the URL derived from the request

	Backup backupView      // issue #124
	MCP    mcpSettingsView // issue #174

	Theme themePicker // issue #175

	Update updateView // issue #129
}

func (s *Server) settingsData(ctx context.Context) (settingsData, error) {
	d := settingsData{
		DefaultModel: s.defaultModel(ctx),
		Fallbacks:    s.fallbacksEnabled(ctx),
		Models:       s.catalog(ctx),
		KeySource:    "none",
		Backup:       backupView{Pending: backup.Pending(s.cfg.DataDir)},
	}
	d.Update = s.updateView(ctx)
	var err error
	if d.MCP, err = s.mcpSettings(ctx); err != nil {
		return d, err
	}
	if d.Theme, err = s.themePicker(ctx); err != nil {
		return d, err
	}
	tech, err := s.store.TechPrefs(ctx)
	if err != nil {
		return d, err
	}
	d.TechPrefs = newTechPrefsView(tech, nil, nil, false)
	d.Cloudflare = s.cloudflareSettingsView(ctx)
	fv, err := s.forgejoSettingsView(ctx)
	if err != nil {
		return d, err
	}
	d.Forgejo = fv
	if d.Notify, err = s.loadNotifyView(ctx, 0); err != nil {
		return d, err
	}
	if d.Balance, err = s.computeBalance(ctx); err != nil {
		return d, err
	}
	if d.Deployments, err = s.store.DeploymentsEnabled(ctx); err != nil {
		return d, err
	}
	if d.NodeURL, _, err = s.store.GetSetting(ctx, store.SettingNodeURL); err != nil {
		return d, err
	}
	if s.cfg.AnthropicAPIKey != "" {
		d.KeySource = "env"
	} else if _, ok, err := s.store.GetSetting(ctx, store.SettingAPIKey); err != nil {
		return d, err
	} else if ok {
		d.KeySource = "stored"
	}
	return d, nil
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	d, err := s.settingsData(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.MCP.URL = s.mcpURL(r)
	d.NodeDerived = strings.TrimRight(s.baseURL(r), "/")
	s.page(w, r, http.StatusOK, "settings", "settings", "Settings", d)
}

func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	model := strings.TrimSpace(r.PostFormValue("default_model"))
	newKey := strings.TrimSpace(r.PostFormValue("api_key"))

	fail := func(msg string) {
		d, err := s.settingsData(ctx)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Error = msg
		s.page(w, r, http.StatusUnprocessableEntity, "settings", "settings", "Settings", d)
	}
	if !llm.ValidModelID(model) {
		fail("Choose a valid default model.")
		return
	}
	if newKey != "" && (len(newKey) < 20 || strings.ContainsAny(newKey, " \t\r\n")) {
		fail("That does not look like an Anthropic API key.")
		return
	}

	if err := s.store.SetSetting(ctx, store.SettingDefaultModel, model); err != nil {
		s.serverError(w, r, err)
		return
	}
	fallbacks := "false"
	if r.PostFormValue("fallbacks") == "on" {
		fallbacks = "true"
	}
	if err := s.store.SetSetting(ctx, store.SettingFallbacks, fallbacks); err != nil {
		s.serverError(w, r, err)
		return
	}
	switch {
	case newKey != "":
		if err := s.store.SetSetting(ctx, store.SettingAPIKey, newKey); err != nil {
			s.serverError(w, r, err)
			return
		}
		_ = s.store.AddEvent(ctx, 0, "info", "settings.api_key", "Stored Anthropic API key was updated")
	case r.PostFormValue("clear_api_key") == "on":
		if err := s.store.DeleteSetting(ctx, store.SettingAPIKey); err != nil {
			s.serverError(w, r, err)
			return
		}
		_ = s.store.AddEvent(ctx, 0, "info", "settings.api_key", "Stored Anthropic API key was removed")
	}
	_ = s.store.AddEvent(ctx, 0, "info", "settings.updated", "Settings updated (default model "+model+")")
	s.setFlash(w, r, "ok", "Settings saved.")
	s.redirect(w, r, "/settings")
}

type connTestData struct {
	OK      bool
	Message string
	Count   int
}

// handleSettingsTest verifies the key via the Models API (no tokens are
// consumed) and caches the model list for the model pickers.
func (s *Server) handleSettingsTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	models, err := s.llm.ListModels(ctx)
	if err != nil {
		s.fragment(w, r, http.StatusOK, "settings", "conn-test", connTestData{Message: llm.Describe(err)})
		return
	}
	b, _ := json.Marshal(models)
	if err := s.store.SetSetting(r.Context(), store.SettingModelsCache, string(b)); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "settings.models", "Refreshed model list from the Anthropic API")
	s.fragment(w, r, http.StatusOK, "settings", "conn-test", connTestData{OK: true, Count: len(models),
		Message: "Connected to the Anthropic API."})
}
