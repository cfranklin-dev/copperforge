-- Issue #126 phase 3: shell sessions on nodes. Each terminal session an
-- administrator opens is recorded: who, when, how it ended, and its output
-- (the last 1 MiB; keystrokes appear as the terminal echoed them, so
-- passwords typed at prompts are not recorded). The last 50 per node are
-- kept.
CREATE TABLE node_shells (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id     INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    actor       TEXT NOT NULL DEFAULT '',
    opened_at   DATETIME NOT NULL,
    closed_at   DATETIME,
    reason      TEXT NOT NULL DEFAULT '',
    transcript  BLOB NOT NULL DEFAULT x'',
    truncated   INTEGER NOT NULL DEFAULT 0,  -- earlier output was dropped
    bytes       INTEGER NOT NULL DEFAULT 0   -- total output, kept or not
);
CREATE INDEX node_shells_node ON node_shells(node_id, id);
