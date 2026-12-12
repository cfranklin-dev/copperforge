-- Issue #154: the Coder's and the app builder's steps may download files
-- from the internet into the repository, when the project opts in.
ALTER TABLE projects ADD COLUMN agent_downloads INTEGER NOT NULL DEFAULT 0;
