-- Ticket types that start a workflow when a ticket of that type is submitted (issue #34).
CREATE TABLE ticket_triggers (
    project_id  INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    ticket_type TEXT NOT NULL,                                               -- bug | feature | question | task
    workflow_id INTEGER NOT NULL REFERENCES workflows(id) ON DELETE CASCADE, -- must belong to project_id
    PRIMARY KEY (project_id, ticket_type)
);
CREATE INDEX ticket_triggers_workflow ON ticket_triggers(workflow_id);
