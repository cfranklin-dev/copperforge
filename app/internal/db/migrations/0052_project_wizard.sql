-- Issue #125: the dev node's public port (0 = the same as static_port,
-- production's), and the usage of the new-project planner's model calls.
ALTER TABLE project_deployments ADD COLUMN dev_port INTEGER NOT NULL DEFAULT 0;

CREATE TABLE project_plans (
    id                 INTEGER PRIMARY KEY,
    project_name       TEXT NOT NULL,
    model              TEXT NOT NULL,
    input_tokens       INTEGER NOT NULL DEFAULT 0,
    cache_read_tokens  INTEGER NOT NULL DEFAULT 0,
    cache_write_tokens INTEGER NOT NULL DEFAULT 0,
    output_tokens      INTEGER NOT NULL DEFAULT 0,
    created_at         DATETIME NOT NULL
);
CREATE INDEX project_plans_created_at ON project_plans(created_at);
