-- Token efficiency and sub-workflows (issues #48, #49, #53, #57, #58, #61).

-- Issue #49: cache reads and cache writes are stored apart from uncached
-- input. Rows written before this migration hold all input in input_tokens.
ALTER TABLE runs ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_messages ADD COLUMN cache_read_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE chat_messages ADD COLUMN cache_write_tokens INTEGER NOT NULL DEFAULT 0;

-- Issue #53: the base prompt modules an agent receives (comma-separated,
-- see prompt.Modules). Existing agents keep every module. Runs snapshot it.
ALTER TABLE agents ADD COLUMN base_modules TEXT NOT NULL DEFAULT 'core,app,copperforge';
ALTER TABLE run_steps ADD COLUMN base_modules TEXT NOT NULL DEFAULT 'core,app,copperforge';

-- Issue #57: what later steps receive from a step through {{step}} and
-- {{.Previous}}: the final turn's text, without tool activity. '' = use output.
ALTER TABLE run_steps ADD COLUMN result TEXT NOT NULL DEFAULT '';

-- Issue #58: a chat reply that started with a server-side compaction block
-- keeps it (raw JSON), so later replies send it back instead of the history.
ALTER TABLE chat_messages ADD COLUMN compaction TEXT NOT NULL DEFAULT '';

-- Issue #61: single-turn steps that are not urgent run through the Message
-- Batches API. batch_id is saved before polling so a restart resumes it.
ALTER TABLE workflow_steps ADD COLUMN batch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN batch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN batch_id TEXT NOT NULL DEFAULT '';

-- Issue #48: a "workflows" step runs other workflows of the project in
-- parallel (comma-separated workflow IDs) and passes their results on.
-- Their runs point at the parent run and step; workers never claim them.
ALTER TABLE workflow_steps ADD COLUMN sub_workflows TEXT NOT NULL DEFAULT '';
ALTER TABLE run_steps ADD COLUMN sub_workflows TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN parent_run_id INTEGER REFERENCES runs(id) ON DELETE CASCADE;
ALTER TABLE runs ADD COLUMN parent_step_id INTEGER;
CREATE INDEX runs_parent_run_id ON runs(parent_run_id);
