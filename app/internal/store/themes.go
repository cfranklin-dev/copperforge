package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// settingBuiltinAdminTheme is the built-in administrator's theme, who has no
// row in users.
const settingBuiltinAdminTheme = "theme_builtin_admin"

const customThemePrefix = "custom-"

// CustomTheme is a theme an administrator imported (issue #175).
type CustomTheme struct {
	ID        int64
	Name      string
	Spec      string // JSON, see package theme
	UpdatedAt time.Time
}

// Key is what a user's theme choice holds.
func (t CustomTheme) Key() string { return customThemePrefix + strconv.FormatInt(t.ID, 10) }

// UserTheme returns the key of a user's theme ("" = Copperforge's own).
func (s *Store) UserTheme(ctx context.Context, userID int64) (string, error) {
	if userID == 0 {
		v, _, err := s.GetSetting(ctx, settingBuiltinAdminTheme)
		return v, err
	}
	var key string
	err := s.db.R.QueryRowContext(ctx, `SELECT theme FROM users WHERE id = ?`, userID).Scan(&key)
	return key, mapErr(err)
}

// SetUserTheme saves a user's theme.
func (s *Store) SetUserTheme(ctx context.Context, userID int64, key string) error {
	if userID == 0 {
		return s.SetSetting(ctx, settingBuiltinAdminTheme, key)
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE users SET theme = ? WHERE id = ?`, key, userID)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// ListThemes returns the imported themes by name.
func (s *Store) ListThemes(ctx context.Context) ([]CustomTheme, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, name, spec, updated_at FROM themes ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CustomTheme
	for rows.Next() {
		var t CustomTheme
		if err := rows.Scan(&t.ID, &t.Name, &t.Spec, &t.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ThemeByKey returns the imported theme with the key, or ErrNotFound.
func (s *Store) ThemeByKey(ctx context.Context, key string) (CustomTheme, error) {
	var t CustomTheme
	id, err := strconv.ParseInt(strings.TrimPrefix(key, customThemePrefix), 10, 64)
	if err != nil || !strings.HasPrefix(key, customThemePrefix) {
		return t, ErrNotFound
	}
	err = s.db.R.QueryRowContext(ctx, `SELECT id, name, spec, updated_at FROM themes WHERE id = ?`, id).Scan(&t.ID, &t.Name, &t.Spec, &t.UpdatedAt)
	return t, mapErr(err)
}

// SaveTheme stores an imported theme. One with the same name is replaced and
// keeps its key, so the people who use it get the new colours.
func (s *Store) SaveTheme(ctx context.Context, name, spec string) (replaced bool, err error) {
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		var id int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM themes WHERE name = ?`, name).Scan(&id)
		switch {
		case err == nil:
			replaced = true
			_, err = tx.ExecContext(ctx, `UPDATE themes SET name = ?, spec = ?, updated_at = ? WHERE id = ?`, name, spec, now, id)
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(ctx, `INSERT INTO themes (name, spec, created_at, updated_at) VALUES (?, ?, ?, ?)`, name, spec, now, now)
		}
		return mapErr(err)
	})
	return replaced, err
}

// DeleteTheme removes an imported theme; the people who used it get
// Copperforge's own colours back.
func (s *Store) DeleteTheme(ctx context.Context, t CustomTheme) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET theme = '' WHERE theme = ?`, t.Key()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ? AND value = ?`, settingBuiltinAdminTheme, t.Key()); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM themes WHERE id = ?`, t.ID)
		if err != nil {
			return err
		}
		return affected(res)
	})
}
