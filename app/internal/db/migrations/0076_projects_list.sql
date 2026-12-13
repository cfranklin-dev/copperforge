-- Issue #194: the Projects list. prod_off/dev_off: an administrator turned
-- the environment's app off; it stays off until a person turns it on or
-- redeploys it (unlike dev_parked, which the next dev deployment ends).
ALTER TABLE project_deployments ADD COLUMN prod_off INTEGER NOT NULL DEFAULT 0;
ALTER TABLE project_deployments ADD COLUMN dev_off INTEGER NOT NULL DEFAULT 0;

-- The last background health check of each deployed app (about once a minute).
CREATE TABLE app_health (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    env        TEXT NOT NULL,                -- prod | dev
    state      TEXT NOT NULL DEFAULT '',     -- '' (not known yet) | up | down
    detail     TEXT NOT NULL DEFAULT '',     -- why the last check failed
    online     TEXT NOT NULL DEFAULT '[]',   -- JSON list of the addresses that answered
    failures   INTEGER NOT NULL DEFAULT 0,   -- failed checks in a row
    checked_at DATETIME NOT NULL,
    changed_at DATETIME NOT NULL,            -- when state last changed
    PRIMARY KEY (project_id, env)
);

-- The columns an administrator shows on the Projects list, comma-separated
-- ('' = the standard set). The built-in administrator's are a setting.
ALTER TABLE users ADD COLUMN project_columns TEXT NOT NULL DEFAULT '';
