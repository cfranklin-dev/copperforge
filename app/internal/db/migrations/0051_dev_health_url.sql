-- Issue #126 phase 5: the dev node's health check URL ('' = dev deploys
-- check only the release marker; health_url is production's).
ALTER TABLE project_deployments ADD COLUMN dev_health_url TEXT NOT NULL DEFAULT '';
