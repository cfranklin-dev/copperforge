-- Spend caps (issue #92), in US dollars at list price; 0 = no cap.
-- A workflow's per-run cap is snapshotted onto each run. A project's cap
-- applies to its runs' spend per UTC day or calendar month.
ALTER TABLE workflows ADD COLUMN cost_cap_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE runs ADD COLUMN cost_cap_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN cost_cap_usd REAL NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN cost_cap_period TEXT NOT NULL DEFAULT 'month';
