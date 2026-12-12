-- Issue #126: nodes, remote servers that run the coppersmith agent.
--
-- A node is added by an administrator (status 'invited') with a single-use
-- join token (only its SHA-256 is stored) that expires after an hour. The
-- agent enrolls with the token and its ed25519 public key ('pending'); the
-- administrator compares the key fingerprint and approves it ('active').
-- The public key is the node's credential: Copperforge stores no secret of
-- the node. facts is the agent's latest self-description (JSON, display
-- only, untrusted).
CREATE TABLE nodes (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT NOT NULL UNIQUE,
    role            TEXT NOT NULL DEFAULT 'dev',      -- dev | prod
    docker          INTEGER NOT NULL DEFAULT 1,       -- rootless Docker for the coppersmith user
    status          TEXT NOT NULL DEFAULT 'invited',  -- invited | pending | active
    join_token_hash TEXT NOT NULL DEFAULT '',
    join_expires_at DATETIME,
    public_key      TEXT NOT NULL DEFAULT '',         -- base64 ed25519
    hostname        TEXT NOT NULL DEFAULT '',
    enroll_ip       TEXT NOT NULL DEFAULT '',
    os_id           TEXT NOT NULL DEFAULT '',
    os_version      TEXT NOT NULL DEFAULT '',
    arch            TEXT NOT NULL DEFAULT '',
    agent_version   TEXT NOT NULL DEFAULT '',
    facts           TEXT NOT NULL DEFAULT '{}',
    last_seen_at    DATETIME,
    approved_at     DATETIME,
    created_at      DATETIME NOT NULL,
    updated_at      DATETIME NOT NULL
);
CREATE UNIQUE INDEX nodes_join_token ON nodes(join_token_hash) WHERE join_token_hash <> '';
CREATE UNIQUE INDEX nodes_public_key ON nodes(public_key) WHERE public_key <> '';
