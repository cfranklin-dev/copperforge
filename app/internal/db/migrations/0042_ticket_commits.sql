-- Ticket commits (issue #120): which commits carry a ticket's change. A
-- ticket run's commit steps (kind 'commit', the code change on the run
-- branch) and merge steps (kind 'merge', the commit on the dev branch) are
-- recorded here, so the link survives the run (deleting a workflow deletes
-- its runs). The portal shows from these whether the change is in the dev
-- or the prod branch.
CREATE TABLE ticket_commits (
    id          INTEGER PRIMARY KEY,
    ticket_id   INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    project_id  INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    run_id      INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    commit_hash TEXT NOT NULL,
    kind        TEXT NOT NULL,  -- commit | merge
    created_at  DATETIME NOT NULL,
    UNIQUE (ticket_id, commit_hash)
);
CREATE INDEX ticket_commits_project ON ticket_commits(project_id);

-- Existing ticket runs: their committed changes and merge commits.
INSERT OR IGNORE INTO ticket_commits (ticket_id, project_id, run_id, commit_hash, kind, created_at)
    SELECT r.ticket_id, w.project_id, r.id, c.commit_hash, 'commit', MIN(c.created_at)
    FROM run_changes c JOIN runs r ON r.id = c.run_id JOIN workflows w ON w.id = r.workflow_id
    JOIN tickets t ON t.id = r.ticket_id
    WHERE r.ticket_id IS NOT NULL AND c.commit_hash <> ''
    GROUP BY r.ticket_id, c.commit_hash;
INSERT OR IGNORE INTO ticket_commits (ticket_id, project_id, run_id, commit_hash, kind, created_at)
    SELECT r.ticket_id, w.project_id, r.id, r.merge_commit, 'merge', COALESCE(r.finished_at, r.created_at)
    FROM runs r JOIN workflows w ON w.id = r.workflow_id JOIN tickets t ON t.id = r.ticket_id
    WHERE r.ticket_id IS NOT NULL AND r.merge_commit <> '';
