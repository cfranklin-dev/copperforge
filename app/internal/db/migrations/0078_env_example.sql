-- Issue #185: the variable names of the project's .env.example after the
-- last merge (space-separated), so a merge reports only the new ones.
ALTER TABLE projects ADD COLUMN env_example_names TEXT NOT NULL DEFAULT '';
