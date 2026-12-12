-- Workflow variables and conditional steps (issue #15).
-- A workflow declares variables with defaults; each run snapshots the resolved
-- values. A step may carry a condition (a template expression) that decides at
-- run time whether it runs or is skipped.

CREATE TABLE workflow_variables (
    id            INTEGER PRIMARY KEY,
    workflow_id   INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    position      INTEGER NOT NULL,
    name          TEXT NOT NULL,
    default_value TEXT NOT NULL DEFAULT '',
    description   TEXT NOT NULL DEFAULT '',
    choices       TEXT NOT NULL DEFAULT '',  -- allowed values, one per line; empty = free text
    created_at    DATETIME NOT NULL,
    updated_at    DATETIME NOT NULL,
    UNIQUE (workflow_id, name)
);
CREATE INDEX workflow_variables_workflow_id ON workflow_variables(workflow_id, position);

ALTER TABLE workflow_steps ADD COLUMN condition TEXT NOT NULL DEFAULT '';

ALTER TABLE runs ADD COLUMN variables TEXT NOT NULL DEFAULT '{}';  -- JSON object of resolved values

ALTER TABLE run_steps ADD COLUMN condition   TEXT NOT NULL DEFAULT '';
ALTER TABLE run_steps ADD COLUMN skip_reason TEXT NOT NULL DEFAULT '';  -- set when the condition was false
