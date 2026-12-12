-- Cloudflare Tunnels (issue #142): one tunnel per node, run by cloudflared
-- as a systemd user service of coppersmith, with hostname -> service
-- routes Copperforge pushes to Cloudflare (ingress and DNS) with the
-- global API token (settings cloudflare_account / cloudflare_token). The
-- tunnel's connector token is never stored: it is read from the API when
-- cloudflared is installed and written only on the node.
CREATE TABLE node_tunnels (
    node_id     INTEGER PRIMARY KEY REFERENCES nodes(id) ON DELETE CASCADE,
    tunnel_id   TEXT NOT NULL DEFAULT '',          -- Cloudflare's UUID ('' until created)
    name        TEXT NOT NULL,                     -- the tunnel's name in Cloudflare
    state       TEXT NOT NULL DEFAULT 'installing', -- installing | on | failed | removing
    version     TEXT NOT NULL DEFAULT '',          -- cloudflared version installed on the node
    error       TEXT NOT NULL DEFAULT '',
    updated_at  TIMESTAMP NOT NULL
);

-- A route publishes a deployed project app (project_id + env; its port
-- follows the deployment settings) or a localhost port of the node at a
-- hostname. Copperforge owns the route's DNS record (dns_record_id) and
-- only ever changes records it created.
CREATE TABLE tunnel_routes (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    node_id       INTEGER NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    hostname      TEXT NOT NULL UNIQUE,
    zone_id       TEXT NOT NULL,
    zone_name     TEXT NOT NULL,
    project_id    INTEGER REFERENCES projects(id) ON DELETE CASCADE, -- NULL = a localhost port
    env           TEXT NOT NULL DEFAULT '',        -- prod | dev for app routes
    scheme        TEXT NOT NULL DEFAULT 'http',    -- http | https (localhost routes)
    port          INTEGER NOT NULL DEFAULT 0,      -- localhost routes
    no_verify     INTEGER NOT NULL DEFAULT 0,      -- https origin without certificate checks
    tunnel_only   INTEGER NOT NULL DEFAULT 0,      -- the app's public port is closed
    prev_health   TEXT NOT NULL DEFAULT '',        -- the health URL tunnel_only replaced, put back when it ends
    dns_record_id TEXT NOT NULL DEFAULT '',
    dns_state     TEXT NOT NULL DEFAULT 'pending', -- pending | ok | error
    dns_error     TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMP NOT NULL,
    updated_at    TIMESTAMP NOT NULL
);
CREATE INDEX tunnel_routes_node ON tunnel_routes(node_id);
CREATE INDEX tunnel_routes_project ON tunnel_routes(project_id);
