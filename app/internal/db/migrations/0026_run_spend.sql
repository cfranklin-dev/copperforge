-- Token usage of step attempts that Retry discarded (follow-up to issue
-- #92): retrying resets a step's counters, so they are kept here first and
-- still count toward spend caps and the balance tracker.
CREATE TABLE run_spend (
    id                 INTEGER PRIMARY KEY,
    run_id             INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    model              TEXT    NOT NULL,
    batch              INTEGER NOT NULL DEFAULT 0,
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    spent_at           DATETIME NOT NULL
);
CREATE INDEX run_spend_run ON run_spend(run_id);
CREATE INDEX run_spend_time ON run_spend(spent_at);
