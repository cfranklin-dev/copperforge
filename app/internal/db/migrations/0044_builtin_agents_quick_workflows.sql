-- Issue #122: the built-in Coder and Summarizer agents and the shared
-- Quick bug fix / Quick feature workflows.
--
-- agents.builtin names a built-in agent ('' = an ordinary agent). Its name,
-- role and prompt come from code (seed.BuiltinAgents) and cannot be changed
-- or deleted; its model, effort and max tokens can.
ALTER TABLE agents ADD COLUMN builtin TEXT NOT NULL DEFAULT '';  -- '' | coder | summarizer
CREATE UNIQUE INDEX agents_builtin ON agents(builtin) WHERE builtin <> '';

-- workflows.global_key marks a project's copy of a shared workflow defined
-- in code (seed.GlobalWorkflows), synced at startup. It cannot be edited or
-- deleted, only disabled for that project. Runs, triggers, webhooks and
-- spend caps stay per project, so the rows keep their project_id.
ALTER TABLE workflows ADD COLUMN global_key TEXT NOT NULL DEFAULT '';  -- '' | bugfix | feature | resolve | docs
ALTER TABLE workflows ADD COLUMN disabled INTEGER NOT NULL DEFAULT 0;   -- 1 = no new runs (global workflows only)
CREATE UNIQUE INDEX workflows_project_global ON workflows(project_id, global_key) WHERE global_key <> '';
-- The keys resolve and docs are internal workflows (the Resolve button and
-- the project documentation): hidden from workflow lists, with a step that
-- runs a profile defined in code instead of an agent.

-- workflow_steps.builtin names that profile (package profile) for an agent
-- step with no agent; runs snapshot its model and prompt like an agent's.
ALTER TABLE workflow_steps ADD COLUMN builtin TEXT NOT NULL DEFAULT '';  -- '' | resolve | docs
