-- Issue #127: an optional managed PostgreSQL database per project (only
-- for the single-container type), one on the prod node and one on the dev
-- node. db_enabled is off by default; db_major is the PostgreSQL major
-- version, saved explicitly when the form is saved (0 = never chosen).
-- Copperforge stores no database secret: the password exists only on the
-- nodes.
ALTER TABLE project_deployments ADD COLUMN db_enabled INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_deployments ADD COLUMN db_major INTEGER NOT NULL DEFAULT 0;

-- The last nightly backup of each environment's database: when it ran, on
-- which node, and its error ('' = it succeeded) or the line naming the
-- saved dump. One row per project and environment.
CREATE TABLE db_backups (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    env        TEXT NOT NULL,
    node_id    INTEGER NOT NULL DEFAULT 0,
    at         DATETIME NOT NULL,
    error      TEXT NOT NULL DEFAULT '',
    detail     TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, env)
);
