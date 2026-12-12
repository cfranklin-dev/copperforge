-- Issue #117: the Project Expert. A ticket whose type starts a workflow is
-- held until the Project Expert has triaged it: one row per ticket,
-- pending until the run is created (done) or triage failed (failed: the run
-- was started without a brief). scope is the size it gave the change
-- (small/large), brief its notes for the agents; answers are the ticket
-- interpreter's questions with the submitter's answers (issue #106),
-- carried into the run input. A restart triages pending rows again.
CREATE TABLE ticket_triage (
    ticket_id   INTEGER PRIMARY KEY REFERENCES tickets(id) ON DELETE CASCADE,
    project_id  INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    status      TEXT NOT NULL DEFAULT 'pending',
    answers     TEXT NOT NULL DEFAULT '',
    scope       TEXT NOT NULL DEFAULT '',
    brief       TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    run_id      INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    created_at  DATETIME NOT NULL,
    finished_at DATETIME
);

-- Every Project Expert call (kind: protocol = maintaining the Forge
-- Protocol, triage = a ticket), for the Cost tab and UsageSince.
CREATE TABLE expert_usage (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    kind               TEXT NOT NULL,
    model              TEXT NOT NULL,
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL
);
CREATE INDEX expert_usage_project ON expert_usage (project_id, created_at);
