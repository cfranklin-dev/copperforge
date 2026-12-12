-- Issue #111 follow-up: the default review blocking policy becomes
-- "medium" (block on medium, high and critical findings). SQLite cannot
-- change a column default in place, so project_deployments is rebuilt with
-- block_on DEFAULT 'medium'; no other table references it. Rows still on
-- 'high' carry the old default (the feature shipped hours before this
-- change), so they move to 'medium' as well.
CREATE TABLE project_deployments_new (
    project_id      INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    enabled         INTEGER NOT NULL DEFAULT 0,
    prod_branch     TEXT NOT NULL DEFAULT 'prod',
    target          TEXT NOT NULL DEFAULT 'ssh',
    host            TEXT NOT NULL DEFAULT '',
    port            INTEGER NOT NULL DEFAULT 22,
    ssh_user        TEXT NOT NULL DEFAULT 'root',
    ssh_private_key TEXT NOT NULL DEFAULT '',
    ssh_public_key  TEXT NOT NULL DEFAULT '',
    host_key        TEXT NOT NULL DEFAULT '',
    api_token       TEXT NOT NULL DEFAULT '',
    region          TEXT NOT NULL DEFAULT '',
    size            TEXT NOT NULL DEFAULT '',
    image           TEXT NOT NULL DEFAULT '',
    server_id       TEXT NOT NULL DEFAULT '',
    deploy_dir      TEXT NOT NULL DEFAULT '',
    deploy_command  TEXT NOT NULL DEFAULT '',
    health_url      TEXT NOT NULL DEFAULT '',
    block_on        TEXT NOT NULL DEFAULT 'medium',
    updated_at      DATETIME NOT NULL
);
INSERT INTO project_deployments_new (project_id, enabled, prod_branch, target, host, port, ssh_user, ssh_private_key,
    ssh_public_key, host_key, api_token, region, size, image, server_id, deploy_dir, deploy_command, health_url,
    block_on, updated_at)
SELECT project_id, enabled, prod_branch, target, host, port, ssh_user, ssh_private_key,
    ssh_public_key, host_key, api_token, region, size, image, server_id, deploy_dir, deploy_command, health_url,
    CASE WHEN block_on = 'high' THEN 'medium' ELSE block_on END, updated_at
FROM project_deployments;
DROP TABLE project_deployments;
ALTER TABLE project_deployments_new RENAME TO project_deployments;
