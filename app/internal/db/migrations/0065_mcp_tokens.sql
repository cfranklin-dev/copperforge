-- Issue #174: access tokens for the MCP server (/mcp), one administrator
-- each. Only the SHA-256 of a token is stored.
CREATE TABLE mcp_tokens (
    id           INTEGER PRIMARY KEY,
    user_id      INTEGER REFERENCES users(id) ON DELETE CASCADE, -- NULL = the built-in administrator
    name         TEXT     NOT NULL,
    token_hash   TEXT     NOT NULL UNIQUE,
    created_at   DATETIME NOT NULL,
    last_used_at DATETIME
);
