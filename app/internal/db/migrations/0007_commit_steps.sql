-- Commit steps (issue #19).
-- A step is either an agent step (a model call) or a commit step, which
-- commits the run's pending repository changes to the run branch. Commit
-- steps have no agent, so workflow_steps.agent_id becomes nullable; SQLite
-- cannot relax NOT NULL in place, so the table is rebuilt (no table
-- references workflow_steps).

CREATE TABLE workflow_steps_new (
    id                INTEGER PRIMARY KEY,
    workflow_id       INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE,
    position          INTEGER NOT NULL,
    name              TEXT NOT NULL,
    kind              TEXT NOT NULL DEFAULT 'agent',  -- agent | commit
    agent_id          INTEGER REFERENCES agents(id) ON DELETE RESTRICT,  -- NULL for commit steps
    prompt_template   TEXT NOT NULL,                  -- commit steps: the commit message template (may be empty)
    requires_approval INTEGER NOT NULL DEFAULT 0,
    condition         TEXT NOT NULL DEFAULT '',
    repo_access       TEXT NOT NULL DEFAULT '',
    created_at        DATETIME NOT NULL,
    updated_at        DATETIME NOT NULL,
    UNIQUE (workflow_id, name)
);
INSERT INTO workflow_steps_new (id, workflow_id, position, name, kind, agent_id, prompt_template, requires_approval, condition,
    repo_access, created_at, updated_at)
    SELECT id, workflow_id, position, name, 'agent', agent_id, prompt_template, requires_approval, condition,
    repo_access, created_at, updated_at FROM workflow_steps;
DROP TABLE workflow_steps;
ALTER TABLE workflow_steps_new RENAME TO workflow_steps;
CREATE INDEX workflow_steps_workflow_id ON workflow_steps(workflow_id, position);
CREATE INDEX workflow_steps_agent_id ON workflow_steps(agent_id);

ALTER TABLE run_steps ADD COLUMN kind TEXT NOT NULL DEFAULT 'agent';
