-- Outbound run notifications (issue #91). project_id 0 is the global target;
-- any other value is a per-project override (kind 'off' silences it).
-- url and token are secrets: write-only in the UI.
CREATE TABLE notification_targets (
    project_id INTEGER PRIMARY KEY,
    kind       TEXT    NOT NULL,
    url        TEXT    NOT NULL DEFAULT '',
    token      TEXT    NOT NULL DEFAULT '',
    events     TEXT    NOT NULL DEFAULT 'run.awaiting_approval,run.failed',
    updated_at DATETIME NOT NULL
);
CREATE TRIGGER notification_targets_project_deleted AFTER DELETE ON projects
BEGIN
    DELETE FROM notification_targets WHERE project_id = OLD.id;
END;
