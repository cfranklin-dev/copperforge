-- Issue #174: a waiting dev deploy remembers that an agent or an MCP client
-- asked for it, so it is reviewed even when the project skips reviews.
ALTER TABLE project_deployments ADD COLUMN dev_agent INTEGER NOT NULL DEFAULT 0;
