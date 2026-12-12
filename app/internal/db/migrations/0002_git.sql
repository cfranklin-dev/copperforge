-- Per-project git repositories (issue #14).
-- Every project gets a repository in the data volume: a clone of repo_url when
-- one is set, otherwise a local repository. Each finished run is committed to
-- its own branch and optionally pushed back to the remote.

ALTER TABLE projects ADD COLUMN git_push        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN git_username    TEXT    NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN git_token       TEXT    NOT NULL DEFAULT '';  -- HTTPS token; never rendered back
ALTER TABLE projects ADD COLUMN ssh_private_key TEXT    NOT NULL DEFAULT '';  -- generated deploy key (OpenSSH PEM)
ALTER TABLE projects ADD COLUMN ssh_public_key  TEXT    NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN ssh_host_key    TEXT    NOT NULL DEFAULT '';  -- pinned on first connection

ALTER TABLE runs ADD COLUMN git_branch   TEXT    NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN git_commit   TEXT    NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN git_pushed   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN git_error    TEXT    NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN git_saved_at DATETIME;
