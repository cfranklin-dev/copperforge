-- Issues #117 and #118 were reverted: drop the schema migrations 0038,
-- 0039 and 0041 added. Rows stay: built-in agents and global workflows
-- become ordinary agents and workflows, retired agents show again, and
-- steps and chats keep the agents the one-time overhaul gave them (the
-- original agents were not recorded). Indexes on a column go before the
-- column (SQLite refuses to drop an indexed column).
DROP INDEX IF EXISTS agents_builtin;
ALTER TABLE agents DROP COLUMN builtin;
ALTER TABLE agents DROP COLUMN retired;
ALTER TABLE agents DROP COLUMN capacity;
ALTER TABLE agents DROP COLUMN model_large;
ALTER TABLE runs DROP COLUMN scope;
ALTER TABLE run_steps DROP COLUMN agent_key;
ALTER TABLE run_steps DROP COLUMN review_hold;

DROP TABLE IF EXISTS ticket_triage;
DROP TABLE IF EXISTS expert_usage;

DROP INDEX IF EXISTS workflows_project_global;
ALTER TABLE workflows DROP COLUMN global_key;
ALTER TABLE workflows DROP COLUMN disabled;

-- One-time flags of the reverted startup upgrades.
DELETE FROM settings WHERE key IN ('agents_overhaul_v1', 'quick_workflows_v2');
