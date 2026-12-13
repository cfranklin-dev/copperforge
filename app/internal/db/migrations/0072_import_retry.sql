-- Issue #186: the import wizard can go back to its confirm form after a run
-- and try again. settings keeps the confirm form's last values (URL-encoded),
-- so the form comes back filled in; ignore_tests lets a verification pass on
-- a successful dev deployment even when the confirmed tests fail.
ALTER TABLE project_imports ADD COLUMN settings TEXT NOT NULL DEFAULT '';
ALTER TABLE project_imports ADD COLUMN ignore_tests INTEGER NOT NULL DEFAULT 0;
