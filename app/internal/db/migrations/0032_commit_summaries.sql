-- Issue #107: Claude Haiku summaries of a commit's diff, made on demand from
-- the Branches tab's commit popup and cached per project and commit so
-- reopening a commit costs nothing. summary stays '' until an attempt
-- succeeds; error holds the last failure. The token counters add up every
-- attempt (failed ones cost tokens too) for the Cost tab and the balance
-- tracker.
CREATE TABLE commit_summaries (
    id                 INTEGER PRIMARY KEY,
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    commit_hash        TEXT NOT NULL,
    summary            TEXT NOT NULL DEFAULT '',
    error              TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL,
    updated_at         DATETIME NOT NULL,
    UNIQUE (project_id, commit_hash)
);
CREATE INDEX commit_summaries_updated ON commit_summaries(updated_at);
