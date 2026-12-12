-- Multiple administrators (issue #86): a user with is_admin = 1 is an
-- administrator with full access, alongside the env-configured one.
ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0;
