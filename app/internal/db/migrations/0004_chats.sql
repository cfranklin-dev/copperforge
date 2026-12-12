-- Dashboard chat: conversations with a model, optionally about one project.
-- Deleting a project keeps its chats (they fall back to "no project").

CREATE TABLE chats (
    id         INTEGER PRIMARY KEY,
    project_id INTEGER REFERENCES projects(id) ON DELETE SET NULL,
    model      TEXT NOT NULL,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);
CREATE INDEX chats_updated_at ON chats(updated_at);

CREATE TABLE chat_messages (
    id            INTEGER PRIMARY KEY,
    chat_id       INTEGER NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    role          TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
    content       TEXT NOT NULL DEFAULT '',
    model         TEXT NOT NULL DEFAULT '',            -- model that wrote an assistant message
    status        TEXT NOT NULL DEFAULT 'done',        -- done | streaming | failed
    error         TEXT NOT NULL DEFAULT '',
    input_tokens  INTEGER NOT NULL DEFAULT 0,
    output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at    DATETIME NOT NULL
);
CREATE INDEX chat_messages_chat_id ON chat_messages(chat_id, id);
