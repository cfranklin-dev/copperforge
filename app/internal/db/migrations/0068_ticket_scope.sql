-- Issue #176: before a ticket trigger starts its workflow, a model call may
-- check the ticket against the project context; a ticket that goes against it
-- waits for an administrator. Off by default, per project, independent of
-- the ticket interpreter.
ALTER TABLE projects ADD COLUMN scope_check INTEGER NOT NULL DEFAULT 0;

-- One check per ticket. state: ok (fits), pending (waiting for an
-- administrator), approved or declined. failed = the check itself could not
-- be made; such a ticket also waits (state pending). reason is for
-- administrators only.
CREATE TABLE ticket_scope (
    id                 INTEGER PRIMARY KEY,
    ticket_id          INTEGER NOT NULL UNIQUE REFERENCES tickets(id) ON DELETE CASCADE,
    state              TEXT NOT NULL,
    failed             INTEGER NOT NULL DEFAULT 0,
    reason             TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL,
    decided_at         DATETIME
);
CREATE INDEX ticket_scope_created ON ticket_scope(created_at);

-- Changes to a project's scope that follow from approved tickets. status:
-- drafting (Claude is writing it), pending (waiting for an administrator),
-- accepted, rejected or removed. note states the decision; accepted notes
-- are kept in the project context (also after Claude rewrites it). edits is
-- the drafted change to the context text (JSON [{"old","new"}]).
CREATE TABLE scope_changes (
    id                 INTEGER PRIMARY KEY,
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    ticket_id          INTEGER REFERENCES tickets(id) ON DELETE SET NULL,
    status             TEXT NOT NULL DEFAULT 'drafting',
    note               TEXT NOT NULL DEFAULT '',
    edits              TEXT NOT NULL DEFAULT '[]',
    error              TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL,
    updated_at         DATETIME NOT NULL,
    drafted_at         DATETIME,               -- when the tokens above were last added to
    decided_at         DATETIME
);
CREATE INDEX scope_changes_project ON scope_changes(project_id, status);
CREATE INDEX scope_changes_drafted ON scope_changes(drafted_at);
