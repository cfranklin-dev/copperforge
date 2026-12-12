-- Issue #111 follow-up: the default deploy command serves a repository
-- without a compose file as a static site with nginx; static_port is the
-- server port it is published on (passed to every deploy command as
-- $COPPERFORGE_STATIC_PORT).
ALTER TABLE project_deployments ADD COLUMN static_port INTEGER NOT NULL DEFAULT 80;
