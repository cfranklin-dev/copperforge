-- Issue #123: deployment types. kind picks the deploy command Copperforge
-- runs: static (nginx installed on the server serves the files),
-- static_docker (an nginx container serves them), container (the
-- repository's Dockerfile is built and run as one container) or custom
-- (the project's own deploy command, or the default compose-or-static
-- script when it has none). Existing projects keep deploying exactly as
-- before, so they become custom.
ALTER TABLE project_deployments ADD COLUMN kind TEXT NOT NULL DEFAULT 'custom';
-- The port the app listens on inside its container (container type only);
-- static_port is the public server port for every type.
ALTER TABLE project_deployments ADD COLUMN app_port INTEGER NOT NULL DEFAULT 8080;
