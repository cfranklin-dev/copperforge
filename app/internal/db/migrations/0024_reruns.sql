-- Rerun from a chosen step (issue #94): the new run links back to its source
-- and to the position it reran from; steps before it are copied from the
-- source (copied = 1, no tokens), and the chosen step may carry an edited
-- prompt that replaces its rendered template.
ALTER TABLE runs ADD COLUMN rerun_of INTEGER REFERENCES runs(id) ON DELETE SET NULL;
ALTER TABLE runs ADD COLUMN rerun_from INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN prompt_override TEXT NOT NULL DEFAULT '';
ALTER TABLE run_steps ADD COLUMN copied INTEGER NOT NULL DEFAULT 0;
