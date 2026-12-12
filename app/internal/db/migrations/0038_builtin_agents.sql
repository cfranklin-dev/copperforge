-- Issue #117: a fixed set of built-in agents replaces custom agents.
-- builtin is the agent's stable key (coder, reviewer, project_expert,
-- designer, merge_resolver, docs_writer, plan_assistant; '' = an agent from
-- before the overhaul). Agents that are not built in are retired: hidden,
-- unusable in new steps, kept so their prompts stay recoverable. The
-- one-time remap of steps and chats happens in Go at startup
-- (store.OverhaulAgents). capacity is how many workflow steps the agent
-- works on at once (per project for the Project Expert); model_large is
-- the model of a run the Project Expert rated large (the Coder's Opus).
ALTER TABLE agents ADD COLUMN builtin TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN retired INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN capacity INTEGER NOT NULL DEFAULT 1;
ALTER TABLE agents ADD COLUMN model_large TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX agents_builtin ON agents (builtin) WHERE builtin != '';

-- A run's size (small | large), fixed when it is created; it picks the
-- Coder's model in the step snapshot. Reruns and child runs inherit it.
ALTER TABLE runs ADD COLUMN scope TEXT NOT NULL DEFAULT 'small';

-- The snapshotted agent's key (queues, the Reviewer's verdict), and the
-- hold a Reviewer that found problems puts on the next step: it pauses for
-- a person like an approval gate. Kept apart from requires_approval, so a
-- rerun does not inherit it.
ALTER TABLE run_steps ADD COLUMN agent_key TEXT NOT NULL DEFAULT '';
ALTER TABLE run_steps ADD COLUMN review_hold INTEGER NOT NULL DEFAULT 0;
