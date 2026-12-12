-- Global workflows (issue #118): the built-in Bug fix, Add feature and
-- Resolve merge conflict workflows. Their steps are defined in code
-- (seed.GlobalWorkflows) and synced into every project at startup; each
-- project has one row per key, which cannot be edited or deleted, only
-- disabled for that project. Runs, triggers, webhooks and spend caps stay
-- per project, so workflows keep their project_id.
ALTER TABLE workflows ADD COLUMN global_key TEXT NOT NULL DEFAULT '';  -- '' = an ordinary workflow; bugfix | feature | resolve
ALTER TABLE workflows ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0;   -- 1 = no new runs (global workflows only)
CREATE UNIQUE INDEX workflows_project_global ON workflows(project_id, global_key) WHERE global_key <> '';
