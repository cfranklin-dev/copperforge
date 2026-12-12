-- Close-ticket steps (issue #36).
-- A run started by a ticket trigger remembers its ticket, so a close-ticket
-- step can close it with a note. A merge step records the merge commit, so
-- the note can reference the merge by its commit ID.
ALTER TABLE runs ADD COLUMN ticket_id INTEGER REFERENCES tickets(id) ON DELETE SET NULL; -- NULL = not started by a ticket
ALTER TABLE runs ADD COLUMN merge_commit TEXT NOT NULL DEFAULT '';                       -- last merge step's commit ('' = none)
CREATE INDEX runs_ticket_id ON runs(ticket_id);
