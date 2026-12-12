-- Issue #62: the one-sentence summaries a step's model writes before each
-- action ("[action] ..." lines, asked for by the base prompt), newest last,
-- one per line. The project page shows the latest as the agent's status
-- (issue #63). Reset when the step (re)starts.
ALTER TABLE run_steps ADD COLUMN actions TEXT NOT NULL DEFAULT '';
