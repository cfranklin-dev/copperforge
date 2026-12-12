-- Issue #97: a project's dev server can run in a container. mode is
-- 'static' (issue #71: files served straight from git) or 'container' (the
-- project's sandbox dev server command, proxied on the dev listener).
ALTER TABLE dev_servers ADD COLUMN mode TEXT NOT NULL DEFAULT 'static';
