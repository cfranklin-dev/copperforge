-- Issue #97: sandboxes. A project's sandbox settings: the image, a setup
-- command run once per sandbox, named commands (one "name: command" per
-- line) that test steps and agents may run, the dev server command and port,
-- environment variables (one NAME=value per line) and the per-command
-- timeout. Settings are read live when a step runs, like the project spend
-- cap; a step snapshots only the command name it runs.
CREATE TABLE project_sandboxes (
    project_id      INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    enabled         INTEGER NOT NULL DEFAULT 0,
    image           TEXT    NOT NULL DEFAULT '',
    setup           TEXT    NOT NULL DEFAULT '',
    commands        TEXT    NOT NULL DEFAULT '',
    dev_command     TEXT    NOT NULL DEFAULT '',
    dev_port        INTEGER NOT NULL DEFAULT 0,
    env             TEXT    NOT NULL DEFAULT '',
    timeout_seconds INTEGER NOT NULL DEFAULT 600,
    updated_at      DATETIME NOT NULL
);

-- sandbox: an agent step gets the sandbox tools (run_command, dev_request,
-- dev_logs). command: the named command a test step runs. allow_failure: a
-- failing test step still succeeds (its output starts with FAILED) so later
-- steps can react.
ALTER TABLE workflow_steps ADD COLUMN sandbox INTEGER NOT NULL DEFAULT 0;
ALTER TABLE workflow_steps ADD COLUMN command TEXT NOT NULL DEFAULT '';
ALTER TABLE workflow_steps ADD COLUMN allow_failure INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN sandbox INTEGER NOT NULL DEFAULT 0;
ALTER TABLE run_steps ADD COLUMN command TEXT NOT NULL DEFAULT '';
ALTER TABLE run_steps ADD COLUMN allow_failure INTEGER NOT NULL DEFAULT 0;
