-- Issue #121: a project can deploy to production without the security review.
ALTER TABLE project_deployments ADD COLUMN skip_review INTEGER NOT NULL DEFAULT 0;
