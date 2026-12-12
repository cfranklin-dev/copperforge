-- Tickets mirrored as issues on the global Forgejo instance (issue #27).
ALTER TABLE tickets ADD COLUMN forge_repo TEXT NOT NULL DEFAULT '';      -- owner/repo the issue lives in
ALTER TABLE tickets ADD COLUMN forge_issue INTEGER NOT NULL DEFAULT 0;   -- issue number; 0 = not mirrored
ALTER TABLE tickets ADD COLUMN forge_url TEXT NOT NULL DEFAULT '';
ALTER TABLE tickets ADD COLUMN forge_error TEXT NOT NULL DEFAULT '';     -- last mirroring failure
