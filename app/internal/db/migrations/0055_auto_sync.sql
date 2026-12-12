-- Automatic sync with the remote (issue #141): when on, Copperforge pushes
-- the dev branch after every change (prod is already pushed on promote),
-- and a push webhook (/hooks/projects/{id}/push, signed with sync_token)
-- pulls commits pushed elsewhere into dev or prod and deploys them.
ALTER TABLE projects ADD COLUMN auto_sync INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN sync_token TEXT NOT NULL DEFAULT '';
-- A pulled prod commit that waits for the running deployment to end.
ALTER TABLE project_deployments ADD COLUMN prod_wanted INTEGER NOT NULL DEFAULT 0;
