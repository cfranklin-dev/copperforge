-- Issue #114: "Troubleshoot with Claude" on a deployment page. One row per
-- troubleshooting session of a deployment; the page shows the latest.
-- status is running, succeeded or failed (a restart fails running ones).
-- log is the list of diagnostics Claude ran over SSH with their (scrubbed,
-- capped) output; report is Claude's Markdown write-up. Tokens are priced
-- like other model calls (UsageSince, the Cost tab).
CREATE TABLE deploy_troubleshoots (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    deployment_id      INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    project_id         INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    status             TEXT NOT NULL DEFAULT 'running',
    report             TEXT NOT NULL DEFAULT '',
    log                TEXT NOT NULL DEFAULT '',
    error              TEXT NOT NULL DEFAULT '',
    model              TEXT NOT NULL DEFAULT '',
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    actor              TEXT NOT NULL DEFAULT '',
    created_at         DATETIME NOT NULL,
    finished_at        DATETIME
);
CREATE INDEX deploy_troubleshoots_deployment ON deploy_troubleshoots (deployment_id, id);
