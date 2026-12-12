-- Issue #180: documentation runs after every merge are opt-in per project.
-- Off for existing projects too; Regenerate docs always works.
ALTER TABLE projects ADD COLUMN docs_auto INTEGER NOT NULL DEFAULT 0;
