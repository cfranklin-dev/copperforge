-- Rigorous import (issue #170): a project imported through the import
-- wizard keeps its state here; while locked, only its Import runs start.
CREATE TABLE project_imports (
    project_id     INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    locked         INTEGER NOT NULL DEFAULT 1,
    phase          TEXT    NOT NULL DEFAULT 'connect',
    plan           TEXT    NOT NULL DEFAULT '',  -- the latest validated analysis (JSON)
    answers        TEXT    NOT NULL DEFAULT '',  -- the administrator's answers so far (text)
    rounds         INTEGER NOT NULL DEFAULT 0,   -- analyses made
    analysis_error TEXT    NOT NULL DEFAULT '',
    test_command   TEXT    NOT NULL DEFAULT '',  -- confirmed by the administrator
    run_id         INTEGER NOT NULL DEFAULT 0,   -- the latest Import run
    merge_commit   TEXT    NOT NULL DEFAULT '',
    created_at     DATETIME NOT NULL,
    updated_at     DATETIME NOT NULL
);

-- One import_verify call (issue #170): the run-branch commit it checked,
-- the test command's result and the dev deployment's.
CREATE TABLE import_verifications (
    id            INTEGER PRIMARY KEY,
    project_id    INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    run_id        INTEGER NOT NULL,
    commit_sha    TEXT    NOT NULL,
    tests         TEXT    NOT NULL,              -- passed | failed | skipped
    tests_output  TEXT    NOT NULL DEFAULT '',
    deployment_id INTEGER NOT NULL DEFAULT 0,
    deploy        TEXT    NOT NULL,              -- the deployment's final status, or failed
    passed        INTEGER NOT NULL DEFAULT 0,
    detail        TEXT    NOT NULL DEFAULT '',
    created_at    DATETIME NOT NULL
);
CREATE INDEX import_verifications_project ON import_verifications(project_id, id);
