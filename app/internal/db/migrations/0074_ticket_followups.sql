-- Issue #190: when the submitter says a resolved ticket still needs work,
-- its workflow starts again with their notes. followups counts the
-- automatic follow-up runs (capped; an administrator can start more),
-- followup_notes holds the submitter's latest "still needs work" comment
-- and followup_resolution the resolution note it answered.
ALTER TABLE tickets ADD COLUMN followups INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tickets ADD COLUMN followup_notes TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN followup_resolution TEXT NOT NULL DEFAULT '';

-- A follow-up may ask the submitter questions again, so a ticket now has
-- one interpretation per round (0 = the ticket itself, N = follow-up N).
CREATE TABLE ticket_questions_new (
    id                 INTEGER PRIMARY KEY,
    ticket_id          INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    round              INTEGER NOT NULL DEFAULT 0,
    state              TEXT NOT NULL,
    intent             TEXT NOT NULL DEFAULT '',
    fields             TEXT NOT NULL DEFAULT '[]',
    answers            TEXT NOT NULL DEFAULT '{}',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL,
    answered_at        DATETIME,
    UNIQUE (ticket_id, round)
);
INSERT INTO ticket_questions_new (id, ticket_id, round, state, intent, fields, answers, model,
        input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, answered_at)
    SELECT id, ticket_id, 0, state, intent, fields, answers, model,
        input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, answered_at
    FROM ticket_questions;
DROP TABLE ticket_questions;
ALTER TABLE ticket_questions_new RENAME TO ticket_questions;
CREATE INDEX ticket_questions_created ON ticket_questions(created_at);

-- Likewise for the scope check: a follow-up's notes are checked too.
CREATE TABLE ticket_scope_new (
    id                 INTEGER PRIMARY KEY,
    ticket_id          INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    round              INTEGER NOT NULL DEFAULT 0,
    state              TEXT NOT NULL,
    failed             INTEGER NOT NULL DEFAULT 0,
    reason             TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL,
    decided_at         DATETIME,
    UNIQUE (ticket_id, round)
);
INSERT INTO ticket_scope_new (id, ticket_id, round, state, failed, reason, model,
        input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, decided_at)
    SELECT id, ticket_id, 0, state, failed, reason, model,
        input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, created_at, decided_at
    FROM ticket_scope;
DROP TABLE ticket_scope;
ALTER TABLE ticket_scope_new RENAME TO ticket_scope;
CREATE INDEX ticket_scope_created ON ticket_scope(created_at);
