-- Issue #126 phase 5: projects deploy to nodes instead of SSH or cloud
-- servers. prod_node_id and dev_node_id pick a node of the matching role
-- (prod deploys of the prod branch, dev deploys of the default branch).
-- The SSH and cloud columns and secrets stay untouched (unused); rows on
-- those targets cannot deploy until a node is picked, and new rows start
-- on the node target. dev_wanted remembers a dev deploy that could not
-- start because another deployment was running (dev_review: it needs the
-- security review, because an unattended merge asked for it).
ALTER TABLE project_deployments ADD COLUMN prod_node_id INTEGER REFERENCES nodes(id) ON DELETE SET NULL;
ALTER TABLE project_deployments ADD COLUMN dev_node_id INTEGER REFERENCES nodes(id) ON DELETE SET NULL;
ALTER TABLE project_deployments ADD COLUMN dev_wanted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_deployments ADD COLUMN dev_review INTEGER NOT NULL DEFAULT 0;
-- deployments.env: prod or dev; node_id: the node it went to.
ALTER TABLE deployments ADD COLUMN env TEXT NOT NULL DEFAULT 'prod';
ALTER TABLE deployments ADD COLUMN node_id INTEGER;
