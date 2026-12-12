-- Dropping pending changes at an approval gate (issue #93): a dropped row is
-- neither pending nor committed; a later write of the same path is pending
-- again. (deleted keeps meaning "the step deleted the file".)
ALTER TABLE run_changes ADD COLUMN dropped INTEGER NOT NULL DEFAULT 0;
