-- Issue #195: administrators submit tickets too. The built-in administrator
-- has no user row, so a ticket's NULL user_id could also mean a deleted
-- user; by_admin marks the built-in administrator's own tickets.
ALTER TABLE tickets ADD COLUMN by_admin INTEGER NOT NULL DEFAULT 0;
