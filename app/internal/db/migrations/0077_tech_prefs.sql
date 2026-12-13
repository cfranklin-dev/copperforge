-- Issue #184: a project's own tech preferences (JSON object by field, see
-- package techprefs; '' = the ones in Settings, setting tech_prefs, apply).
ALTER TABLE projects ADD COLUMN tech_prefs TEXT NOT NULL DEFAULT '';
