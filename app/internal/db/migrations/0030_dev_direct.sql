-- Issue #101: a project's container dev server can also be published on a
-- port of the Docker host (the runner picks it from
-- AGENTFLOW_RUNNER_PUBLISH_PORTS), for clients that cannot use the dev
-- listener's per-project subdomain. Off by default; unauthenticated.
ALTER TABLE dev_servers ADD COLUMN direct INTEGER NOT NULL DEFAULT 0;
