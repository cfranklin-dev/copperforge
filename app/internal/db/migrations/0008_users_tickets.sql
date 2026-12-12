-- Portal users and tickets (issue #30).
-- The administrator stays env-configured; users are non-admin accounts that
-- may only use the ticket portal for the projects they are members of.

CREATE TABLE users (
    id            INTEGER PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name  TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL,           -- bcrypt
    created_at    DATETIME NOT NULL,
    updated_at    DATETIME NOT NULL
);

CREATE TABLE project_members (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (project_id, user_id)
);
CREATE INDEX project_members_user_id ON project_members(user_id);

-- NULL user_id = administrator session. Deleting a user ends their sessions.
ALTER TABLE sessions ADD COLUMN user_id INTEGER REFERENCES users(id) ON DELETE CASCADE;
CREATE INDEX sessions_user_id ON sessions(user_id);

CREATE TABLE tickets (
    id         INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    user_id    INTEGER REFERENCES users(id) ON DELETE SET NULL, -- submitter; NULL = administrator or deleted user
    title      TEXT NOT NULL,
    body       TEXT NOT NULL DEFAULT '',
    type       TEXT NOT NULL DEFAULT 'bug',      -- bug | feature | question | task
    priority   TEXT NOT NULL DEFAULT 'normal',   -- low | normal | high | urgent
    status     TEXT NOT NULL DEFAULT 'open',     -- open | in_progress | resolved | closed
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);
CREATE INDEX tickets_project_id ON tickets(project_id, status);
CREATE INDEX tickets_user_id ON tickets(user_id);

CREATE TABLE ticket_comments (
    id         INTEGER PRIMARY KEY,
    ticket_id  INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    user_id    INTEGER REFERENCES users(id) ON DELETE SET NULL, -- NULL = administrator (see author)
    author     TEXT NOT NULL,                                    -- display name at the time of writing
    body       TEXT NOT NULL,
    created_at DATETIME NOT NULL
);
CREATE INDEX ticket_comments_ticket_id ON ticket_comments(ticket_id);
