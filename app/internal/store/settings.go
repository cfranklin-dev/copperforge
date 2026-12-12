package store

import (
	"context"
	"database/sql"
	"errors"
)

// Setting keys.
const (
	SettingAPIKey       = "anthropic_api_key"
	SettingDefaultModel = "default_model"
	SettingFallbacks    = "fallbacks_enabled"
	SettingMCPEnabled   = "mcp_enabled"  // the MCP server at /mcp (issue #174)
	SettingModelsCache  = "models_cache" // JSON list from the Models API

	// Optional global Forgejo instance (issue #27).
	SettingForgejoURL    = "forgejo_url"
	SettingForgejoToken  = "forgejo_token" // write-only in the UI
	SettingForgejoMirror = "forgejo_mirror_tickets"
)

// ForgejoSettings is the global Forgejo integration. Enabled means a URL
// and token are both set.
type ForgejoSettings struct {
	URL           string
	Token         string
	MirrorTickets bool
}

// Enabled reports whether the integration is configured.
func (f ForgejoSettings) Enabled() bool { return f.URL != "" && f.Token != "" }

// Forgejo loads the global Forgejo settings.
func (s *Store) Forgejo(ctx context.Context) (ForgejoSettings, error) {
	var f ForgejoSettings
	var err error
	if f.URL, _, err = s.GetSetting(ctx, SettingForgejoURL); err != nil {
		return f, err
	}
	if f.Token, _, err = s.GetSetting(ctx, SettingForgejoToken); err != nil {
		return f, err
	}
	m, _, err := s.GetSetting(ctx, SettingForgejoMirror)
	f.MirrorTickets = m == "true"
	return f, err
}

// GetSetting returns a setting value and whether it exists.
func (s *Store) GetSetting(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := s.db.R.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// SetSetting creates or replaces a setting.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.W.ExecContext(ctx,
		`INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, s.now())
	return err
}

// DeleteSetting removes a setting.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return err
}
