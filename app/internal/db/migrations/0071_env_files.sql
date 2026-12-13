-- The .env files of projects' dev and prod apps (issue #183). Secrets. A
-- project without a row for an environment keeps the file made by hand on
-- the node. version counts saves; applied_version is the one the app on
-- applied_node_id last got (0 = none yet).
CREATE TABLE project_env_files (
    project_id      INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    env             TEXT NOT NULL CHECK (env IN ('prod', 'dev')),
    content         TEXT NOT NULL DEFAULT '',
    version         INTEGER NOT NULL DEFAULT 1,
    applied_version INTEGER NOT NULL DEFAULT 0,
    applied_node_id INTEGER NOT NULL DEFAULT 0,
    applied_at      TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL,
    PRIMARY KEY (project_id, env)
);
