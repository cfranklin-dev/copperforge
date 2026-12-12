-- Issue #160: the name of the tool a running step called last, so the ticket
-- pages can show a generic phase ("Reading the code", "Editing files") to
-- the submitter without showing agent text.
ALTER TABLE run_steps ADD COLUMN last_tool TEXT NOT NULL DEFAULT '';
