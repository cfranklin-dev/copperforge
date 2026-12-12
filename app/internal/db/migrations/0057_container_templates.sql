-- Container templates (issue #143): a project's services, storage,
-- networks and exposed ports, edited on its Docker tab and compiled into
-- docker compose files committed to its repository (.copperforge/). The
-- template replaces the static_docker and container deployment types; the
-- deployment kind of a project with a template is 'compose'.
--
-- spec is the template as JSON (package compose), validated by the store on
-- every write. compiled_commit is the commit that last wrote the compose
-- files ('' = never committed: deployments then ship the files compiled
-- from the template with the release).
CREATE TABLE container_templates (
    project_id      INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    spec            TEXT NOT NULL,
    compiled_commit TEXT NOT NULL DEFAULT '',
    compile_error   TEXT NOT NULL DEFAULT '',
    created_at      TIMESTAMP NOT NULL,
    updated_at      TIMESTAMP NOT NULL
);

-- Proposals of a template: made by a run's propose_container_template
-- tool (or the deployment autofill), inert until an administrator accepts
-- one on the Docker tab.
CREATE TABLE template_proposals (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id  INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    run_id      INTEGER REFERENCES runs(id) ON DELETE SET NULL,
    source      TEXT NOT NULL,                    -- run | autofill
    summary     TEXT NOT NULL DEFAULT '',
    spec        TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'pending',  -- pending | accepted | rejected
    decided_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMP NOT NULL,
    decided_at  TIMESTAMP
);
CREATE INDEX template_proposals_project ON template_proposals(project_id, status);

-- The public ports of a template beyond the primary one (static_port /
-- dev_port), per environment, as comma-separated "port/proto" entries:
-- the node checks and the firewall cover them too.
ALTER TABLE project_deployments ADD COLUMN extra_ports_prod TEXT NOT NULL DEFAULT '';
ALTER TABLE project_deployments ADD COLUMN extra_ports_dev TEXT NOT NULL DEFAULT '';
