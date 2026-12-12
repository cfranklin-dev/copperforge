-- AgentFlow initial schema.
-- Timestamps are stored as DATETIME (UTC). Booleans are INTEGER 0/1.

CREATE TABLE settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at DATETIME NOT NULL
);

CREATE TABLE sessions (
    id_hash    TEXT PRIMARY KEY,           -- SHA-256 of the cookie value; raw token never stored
    csrf_token TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL
);
CREATE INDEX sessions_expires_at ON sessions(expires_at);

CREATE TABLE projects (
    id             INTEGER PRIMARY KEY,
    name           TEXT NOT NULL UNIQUE COLLATE NOCASE,
    repo_url       TEXT NOT NULL DEFAULT '',
    default_branch TEXT NOT NULL DEFAULT 'main',
    description    TEXT NOT NULL DEFAULT '',
    context        TEXT NOT NULL DEFAULT '',  -- long-form notes injected into prompts
    created_at     DATETIME NOT NULL,
    updated_at     DATETIME NOT NULL
);

CREATE TABLE agents (
    id            INTEGER PRIMARY KEY,
    name          TEXT NOT NULL UNIQUE COLLATE NOCASE,
    role          TEXT NOT NULL DEFAULT '',
    model         TEXT NOT NULL,
    effort        TEXT NOT NULL DEFAULT 'high',
    max_tokens    INTEGER NOT NULL DEFAULT 64000,
    system_prompt TEXT NOT NULL DEFAULT '',
    created_at    DATETIME NOT NULL,
    updated_at    DATETIME NOT NULL
);

CREATE TABLE workflows (
    id              INTEGER PRIMARY KEY,
    project_id      INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    webhook_token   TEXT NOT NULL,
    webhook_enabled INTEGER NOT NULL DEFAULT 0,
    created_at      DATETIME NOT NULL,
    updated_at      DATETIME NOT NULL,
    UNIQUE (project_id, name)
);
CREATE INDEX workflows_project_id ON workflows(project_id);

CREATE TABLE workflow_steps (
    id                INTEGER PRIMARY KEY,
    workflow_id       INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    position          INTEGER NOT NULL,
    name              TEXT NOT NULL,
    agent_id          INTEGER NOT NULL REFERENCES agents(id) ON DELETE RESTRICT,
    prompt_template   TEXT NOT NULL,
    requires_approval INTEGER NOT NULL DEFAULT 0,
    created_at        DATETIME NOT NULL,
    updated_at        DATETIME NOT NULL,
    UNIQUE (workflow_id, name)
);
CREATE INDEX workflow_steps_workflow_id ON workflow_steps(workflow_id, position);
CREATE INDEX workflow_steps_agent_id ON workflow_steps(agent_id);

-- A run snapshots the workflow (steps + agent configuration) at creation time so
-- later edits never change an in-flight or historical run.
CREATE TABLE runs (
    id            INTEGER PRIMARY KEY,
    workflow_id   INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    trigger       TEXT NOT NULL,              -- manual | webhook
    input         TEXT NOT NULL DEFAULT '',
    status        TEXT NOT NULL,              -- queued | running | awaiting_approval | succeeded | failed | canceled
    error         TEXT NOT NULL DEFAULT '',
    input_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at    DATETIME NOT NULL,
    started_at    DATETIME,
    finished_at   DATETIME
);
CREATE INDEX runs_status ON runs(status, id);
CREATE INDEX runs_workflow_id ON runs(workflow_id, id);

CREATE TABLE run_steps (
    id                INTEGER PRIMARY KEY,
    run_id            INTEGER NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    position          INTEGER NOT NULL,
    name              TEXT NOT NULL,
    agent_name        TEXT NOT NULL,
    model             TEXT NOT NULL,
    effort            TEXT NOT NULL,
    max_tokens        INTEGER NOT NULL,
    system_prompt     TEXT NOT NULL DEFAULT '',
    prompt_template   TEXT NOT NULL,
    requires_approval INTEGER NOT NULL DEFAULT 0,
    status            TEXT NOT NULL,          -- pending | awaiting_approval | running | succeeded | failed | skipped | canceled
    prompt            TEXT NOT NULL DEFAULT '',
    output            TEXT NOT NULL DEFAULT '',
    stop_reason       TEXT NOT NULL DEFAULT '',
    served_model      TEXT NOT NULL DEFAULT '',
    input_tokens      INTEGER NOT NULL DEFAULT 0,
    output_tokens     INTEGER NOT NULL DEFAULT 0,
    error             TEXT NOT NULL DEFAULT '',
    approved_at       DATETIME,
    started_at        DATETIME,
    finished_at       DATETIME,
    UNIQUE (run_id, position)
);

CREATE TABLE events (
    id         INTEGER PRIMARY KEY,
    run_id     INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    level      TEXT NOT NULL DEFAULT 'info',  -- info | warn | error
    kind       TEXT NOT NULL,                 -- e.g. run.created, step.failed, settings.updated
    message    TEXT NOT NULL,
    created_at DATETIME NOT NULL
);
CREATE INDEX events_created_at ON events(id DESC);
CREATE INDEX events_run_id ON events(run_id);
