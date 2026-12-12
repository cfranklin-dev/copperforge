-- Link activity-log entries to projects for the project Logs tab (issue #31).
-- SET NULL keeps the audit trail when a project is deleted.
ALTER TABLE events ADD COLUMN project_id INTEGER REFERENCES projects(id) ON DELETE SET NULL;

UPDATE events SET project_id = (
    SELECT w.project_id FROM runs r JOIN workflows w ON w.id = r.workflow_id WHERE r.id = events.run_id
) WHERE run_id IS NOT NULL;

CREATE INDEX events_project_id ON events(project_id, id);
