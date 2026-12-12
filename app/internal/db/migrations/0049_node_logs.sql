-- Issue #126 phase 4: the logs a node's agent tails (as coppersmith) for
-- its Logs tab, one source per line: a file path, journal:<unit> or
-- docker:<container> (nodeproto.ParseLogSources).
ALTER TABLE nodes ADD COLUMN log_sources TEXT NOT NULL DEFAULT '';
-- Approved nodes are set up again on their next connect, so coppersmith
-- joins the adm and systemd-journal groups the tails need.
UPDATE nodes SET setup_wanted = 1 WHERE status = 'active';
