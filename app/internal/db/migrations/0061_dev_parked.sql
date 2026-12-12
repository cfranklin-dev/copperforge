-- Issue #162: dev is parked while it runs the same commit as prod: its app
-- is stopped on the dev node and its tunnel routes are left out of the
-- tunnel (the route rows stay, so the next dev deployment restores them).
ALTER TABLE project_deployments ADD COLUMN dev_parked INTEGER NOT NULL DEFAULT 0;
