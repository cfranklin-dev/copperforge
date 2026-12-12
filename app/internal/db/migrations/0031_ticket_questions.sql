-- Issue #106: before a ticket trigger starts its workflow, an interpreter
-- model call may ask the portal submitter for missing information. Off by
-- default; an administrator turns it on per project on the Tickets tab.
ALTER TABLE projects ADD COLUMN ticket_interpreter INTEGER NOT NULL DEFAULT 0;

-- One interpretation per ticket. fields holds the validated questions
-- (JSON array, field IDs assigned by Copperforge), answers the submitter's
-- validated answers (JSON object keyed by field ID). state: pending (waiting
-- for answers), answered, skipped (an administrator started the workflow
-- without answers), none (nothing was missing) or failed (the model call or
-- its reply was unusable; the workflow started as before). Token counts are
-- kept for the Cost tab and the balance tracker.
CREATE TABLE ticket_questions (
    id                 INTEGER PRIMARY KEY,
    ticket_id          INTEGER NOT NULL UNIQUE REFERENCES tickets(id) ON DELETE CASCADE,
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
    answered_at        DATETIME
);
CREATE INDEX ticket_questions_created ON ticket_questions(created_at);
