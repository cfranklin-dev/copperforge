-- Claude analysis of a project's repository (issue #18).
-- An opt-in call to Claude Opus 5.5 that reads the repository's documentation
-- and file listing and writes the project context. The status is kept so the
-- project page can show a running or failed analysis.

ALTER TABLE projects ADD COLUMN analysis_status TEXT NOT NULL DEFAULT '';  -- '' | running | done | failed
ALTER TABLE projects ADD COLUMN analysis_error  TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN analyzed_at     DATETIME;
