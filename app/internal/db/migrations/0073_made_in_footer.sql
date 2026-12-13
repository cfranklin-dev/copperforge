-- Issue #189: agents add a "Made in Copperforge" footer to web apps unless
-- the project opts out. Stored as the opt-out so every existing and new
-- project has the footer by default.
ALTER TABLE projects ADD COLUMN made_in_off INTEGER NOT NULL DEFAULT 0;
