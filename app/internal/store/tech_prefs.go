package store

import (
	"context"

	"copperforge/internal/techprefs"
)

// SettingTechPrefs holds the instance's tech preferences (issue #184).
const SettingTechPrefs = "tech_prefs"

// TechPrefs returns the instance's tech preferences.
func (s *Store) TechPrefs(ctx context.Context) (techprefs.Prefs, error) {
	v, _, err := s.GetSetting(ctx, SettingTechPrefs)
	return techprefs.Parse(v), err
}

// ProjectTechPrefs returns the fields a project replaces.
func (s *Store) ProjectTechPrefs(ctx context.Context, projectID int64) (techprefs.Prefs, error) {
	var v string
	err := s.db.R.QueryRowContext(ctx, `SELECT tech_prefs FROM projects WHERE id = ?`, projectID).Scan(&v)
	return techprefs.Parse(v), mapErr(err)
}

// SetProjectTechPrefs saves the fields a project replaces.
func (s *Store) SetProjectTechPrefs(ctx context.Context, projectID int64, p techprefs.Prefs) error {
	return s.setProjectColumns(ctx, projectID, `tech_prefs = ?`, p.String())
}

// TechPrefsNote returns the preferences that apply to a project (0 = one
// that does not exist yet) for its prompts; "" when there are none.
func (s *Store) TechPrefsNote(ctx context.Context, projectID int64) string {
	p, err := s.TechPrefs(ctx)
	if err != nil {
		return ""
	}
	if projectID != 0 {
		own, err := s.ProjectTechPrefs(ctx, projectID)
		if err != nil {
			return ""
		}
		p = own.Over(p)
	}
	return p.Note()
}
