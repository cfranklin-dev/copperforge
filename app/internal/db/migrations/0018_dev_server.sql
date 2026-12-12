-- Issue #71: a per-project dev server. Copperforge serves the project's
-- repository files at a stable address straight from git objects. enabled
-- turns it on; commit_hash pins the commit served ('' = follow the default
-- branch); root is the directory served as the site root ('' = repository root).
CREATE TABLE dev_servers (
    project_id  INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    enabled     INTEGER NOT NULL DEFAULT 0,
    commit_hash TEXT NOT NULL DEFAULT '',
    root        TEXT NOT NULL DEFAULT '',
    updated_at  DATETIME NOT NULL
);
