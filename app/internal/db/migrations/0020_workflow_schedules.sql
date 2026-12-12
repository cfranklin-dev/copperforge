-- Scheduled workflow triggers (issue #90): at most one schedule per workflow.
-- spec is "every Nh", "daily HH:MM" or a five-field cron expression (UTC);
-- variables is a JSON object of fixed values for the scheduled runs.
CREATE TABLE workflow_schedules (
    workflow_id INTEGER PRIMARY KEY REFERENCES workflows(id) ON DELETE CASCADE,
    spec        TEXT    NOT NULL,
    input       TEXT    NOT NULL DEFAULT '',
    variables   TEXT    NOT NULL DEFAULT '{}',
    enabled     INTEGER NOT NULL DEFAULT 1,
    next_run_at DATETIME,
    last_run_at DATETIME,
    last_run_id INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    last_error  TEXT    NOT NULL DEFAULT '',
    updated_at  DATETIME NOT NULL
);
CREATE INDEX workflow_schedules_due ON workflow_schedules(enabled, next_run_at);
