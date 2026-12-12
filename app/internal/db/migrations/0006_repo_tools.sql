-- Repository tools for workflow steps and chat (issue #23).
-- A step may read the project repository, or read and write it. Writes made
-- during a run are kept here as pending changes (an append-only log: the
-- latest row per path wins) until they are committed; reads see them on top
-- of the run's base commit.

ALTER TABLE workflow_steps ADD COLUMN repo_access TEXT NOT NULL DEFAULT '';  -- '' | read | write
ALTER TABLE run_steps      ADD COLUMN repo_access TEXT NOT NULL DEFAULT '';

ALTER TABLE runs ADD COLUMN repo_base TEXT NOT NULL DEFAULT '';  -- commit tools read from until the run branch exists

CREATE TABLE run_changes (
    id          INTEGER PRIMARY KEY,
    run_id      INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    run_step_id INTEGER NOT NULL REFERENCES run_steps(id) ON DELETE CASCADE,
    path        TEXT NOT NULL,
    content     TEXT NOT NULL DEFAULT '',
    deleted     INTEGER NOT NULL DEFAULT 0,
    commit_hash TEXT NOT NULL DEFAULT '',  -- set once committed to the run branch
    created_at  DATETIME NOT NULL
);
CREATE INDEX run_changes_run_id ON run_changes(run_id, path, id);
