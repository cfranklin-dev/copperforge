-- Project reconcile (issue #178): a project's project_imports row is either
-- its import or its latest reconcile; both lock the project the same way.
ALTER TABLE project_imports ADD COLUMN kind TEXT NOT NULL DEFAULT 'import';        -- import | reconcile
ALTER TABLE project_imports ADD COLUMN scope TEXT NOT NULL DEFAULT '';             -- reconcile: minimal | full
ALTER TABLE project_imports ADD COLUMN notes TEXT NOT NULL DEFAULT '';             -- what the administrator asked for
ALTER TABLE project_imports ADD COLUMN health_url TEXT NOT NULL DEFAULT '';        -- checked by the trial deployments
ALTER TABLE project_imports ADD COLUMN proposal_id INTEGER NOT NULL DEFAULT 0;     -- the proposed container template (0 = unchanged)
ALTER TABLE project_imports ADD COLUMN base_commit TEXT NOT NULL DEFAULT '';       -- the dev commit the first run started from
ALTER TABLE project_imports ADD COLUMN dev_tip TEXT NOT NULL DEFAULT '';           -- where the dev branch must still be to accept
ALTER TABLE project_imports ADD COLUMN code_state TEXT NOT NULL DEFAULT '';        -- '' (undecided) | none | accepted | rejected
ALTER TABLE project_imports ADD COLUMN template_state TEXT NOT NULL DEFAULT '';

-- The template proposal a verification deployed with (0 = the project's own).
ALTER TABLE import_verifications ADD COLUMN proposal_id INTEGER NOT NULL DEFAULT 0;

-- A trial deployment to dev carries the proposed template and health URL
-- itself, so the project's live settings (and prod) are not touched.
ALTER TABLE deployments ADD COLUMN trial_template TEXT NOT NULL DEFAULT '';
ALTER TABLE deployments ADD COLUMN trial_health_url TEXT NOT NULL DEFAULT '';
