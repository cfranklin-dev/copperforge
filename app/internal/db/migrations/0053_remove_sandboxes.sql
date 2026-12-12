-- Issue #128: the dev server, its Cloudflare tunnel and sandboxes were
-- removed. Their tables stay (forward-only migrations), but the tunnel
-- token is a secret with no use left, so it is cleared.
UPDATE dev_tunnels SET token = '';

-- The steps' sandbox column now means "dev node tools". Steps that had the
-- old sandbox tools do not inherit them: the new tools are opt-in.
UPDATE workflow_steps SET sandbox = 0;
UPDATE run_steps SET sandbox = 0 WHERE status IN ('pending', 'running');
