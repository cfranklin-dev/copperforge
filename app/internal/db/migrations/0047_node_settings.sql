-- Issue #126 phase 2: node settings and server setup.
--
-- firewall, extra_ports (comma-separated TCP ports) and auto_upgrades are
-- what the agent sets up besides the coppersmith user and rootless Docker
-- (nodes.docker). setup_wanted marks a node whose settings changed (or that
-- was just approved) and still has to be set up; the setup starts when its
-- agent is connected. setup_steps holds each step's state as JSON
-- ({"user":{"state":"ok","detail":"..."},...}); setup_log is the last
-- setup's output (capped).
ALTER TABLE nodes ADD COLUMN firewall INTEGER NOT NULL DEFAULT 1;
ALTER TABLE nodes ADD COLUMN extra_ports TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN auto_upgrades INTEGER NOT NULL DEFAULT 1;
ALTER TABLE nodes ADD COLUMN setup_wanted INTEGER NOT NULL DEFAULT 0;
ALTER TABLE nodes ADD COLUMN setup_status TEXT NOT NULL DEFAULT '';  -- '' | running | succeeded | failed
ALTER TABLE nodes ADD COLUMN setup_steps TEXT NOT NULL DEFAULT '{}';
ALTER TABLE nodes ADD COLUMN setup_log TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN setup_error TEXT NOT NULL DEFAULT '';
ALTER TABLE nodes ADD COLUMN setup_started_at DATETIME;
ALTER TABLE nodes ADD COLUMN setup_finished_at DATETIME;
-- Nodes approved before this migration get set up on their next connect.
UPDATE nodes SET setup_wanted = 1 WHERE status = 'active';
