-- Issue #109: a Cloudflare tunnel for a project's container dev server. The
-- runner starts cloudflared (remotely-managed tunnel, token below) next to
-- the dev server container while both are on. token is a secret: it is
-- write-only in the UI, loaded only by DevTunnelToken, and never reaches
-- templates, prompts, agents or the dev server's own container. hostname is
-- the public hostname configured in the Cloudflare dashboard, shown as a
-- link only.
CREATE TABLE dev_tunnels (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    enabled    INTEGER NOT NULL DEFAULT 0,
    token      TEXT NOT NULL DEFAULT '',
    hostname   TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL
);
