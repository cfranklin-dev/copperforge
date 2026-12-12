# Deployment and operations

Copperforge runs **only** as a Docker Compose service. The binary refuses to start outside a container (it checks for `/.dockerenv` or `/run/.containerenv`), so the database and API keys always live in the managed volume. TLS is expected to terminate at your reverse proxy.

Copperforge was previously called AgentFlow. Configuration and storage names keep the old spelling so existing installs keep working: the `AGENTFLOW_*` environment variables, the `agentflow` compose service and `agentflow-data` volume, `agentflow.db`, `agentflow/*` git branches, `.agentflow/` run records and the `X-AgentFlow-Token` webhook header.

## Requirements

- Docker Engine with the Compose v2 plugin (`docker compose`). BuildKit is optional; the Dockerfile also builds with the legacy builder.
- An Anthropic API key.
- A reverse proxy for HTTPS, such as Caddy, nginx or Traefik. You can try Copperforge on `http://127.0.0.1:8080` without one.

## Quick start

On a fresh Linux host, `scripts/install.sh` does all of this interactively: it asks for the basic settings, installs Docker (apt, dnf or pacman), writes `docker/.env` (backing up an existing one), optionally opens the web interface to the LAN, builds and starts the stack, and writes a summary to `~/copperforge-install.txt` for the user who ran it. Run it from the checkout as a user with sudo (`scripts/install.sh --dry-run` shows what it would do). By hand:

```sh
cp docker/.env.example docker/.env
$EDITOR docker/.env                                  # set AGENTFLOW_ADMIN_PASSWORD and ANTHROPIC_API_KEY
docker compose -f docker/compose.yaml up -d --build
docker compose -f docker/compose.yaml ps             # wait for "healthy"
```

The app listens on `127.0.0.1:8080` on the host. Point your reverse proxy at it, open the site and log in with the admin password (leave the user name blank). Further administrators and portal users for the ticket portal are created in the app (**Tickets → Users**; tick *Administrator* for full access).

The image build runs the full test suite. If a test fails, the build fails and nothing is deployed.

## Configuration

All settings are environment variables, set in `docker/.env` (which git ignores).

| Variable | Default | Description |
|---|---|---|
| `AGENTFLOW_ADMIN_PASSWORD` | — | Admin login password (minimum 12 characters). Required unless a hash is set or auth is disabled. |
| `AGENTFLOW_ADMIN_PASSWORD_HASH` | — | bcrypt hash used instead of the plain password. Generate one (see below) and write each `$` as `$$` in `.env`. |
| `ANTHROPIC_API_KEY` | — | Anthropic API key. If empty, enter one on the Settings page (stored in the volume). The environment value always wins. |
| `AGENTFLOW_BASE_URL` | derived | Public URL, e.g. `https://agentflow.example.com`. Used to display webhook URLs and for run links in notifications. Without it the URL is derived from `X-Forwarded-Proto` and `X-Forwarded-Host`/`Host`. |
| `AGENTFLOW_WORKERS` | `2` | Runs executed concurrently (1–32), across projects: a project runs one run at a time. Lower it if you hit Anthropic rate limits. |
| `AGENTFLOW_COOKIE_SECURE` | `auto` | Session cookie `Secure` flag: `auto` (when the proxy sends `X-Forwarded-Proto: https`), `true`, or `false`. |
| `AGENTFLOW_SESSION_HOURS` | `168` | Session lifetime. |
| `AGENTFLOW_AUTH_DISABLED` | `false` | Set to `true` **only** if the proxy authenticates every request (SSO or forward auth). Everyone who gets through the proxy is the administrator, and ticket-portal users cannot sign in. CSRF protection stays active. |
| `AGENTFLOW_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. Logs are JSON on stdout. |
| `AGENTFLOW_PORT` | `8080` | Host port (see `compose.yaml`). |
| `AGENTFLOW_BIND_ADDR` | `127.0.0.1` | Host address the port is published on. `0.0.0.0` opens it to the LAN or a proxy on another machine. |
| `AGENTFLOW_GIT_AUTHOR_NAME` | `Copperforge` | Author name on run commits. |
| `AGENTFLOW_GIT_AUTHOR_EMAIL` | `copperforge@localhost` | Author email on run commits. |
| `AGENTFLOW_RUNNER_URL` | — | The runner service, e.g. `http://runner:8090`, which builds the coppersmith node agent (see [Runner service](#runner-service)). Needed before the first node is added. |
| `AGENTFLOW_RUNNER_TOKEN` | — | Shared secret between Copperforge and the runner, at least 32 characters (`openssl rand -hex 32`). Required with `AGENTFLOW_RUNNER_URL`. |
| `AGENTFLOW_CLOUDFLARE_API_URL` | Cloudflare's | Cloudflare API base URL used by node tunnels. Only for an API proxy or a test stand-in; the API token itself is set under **Settings → Cloudflare**. |
| `AGENTFLOW_UPDATER_TOKEN` | — | Shared secret between Copperforge and the host updater (`docker/updater.py`), at least 32 characters. Empty turns **Settings → Copperforge updates** off (see [Updating Copperforge](#updating-copperforge)). |
| `AGENTFLOW_UPDATER_URL` | `http://127.0.0.1:<AGENTFLOW_PORT>` | Read only by the host updater: where it reaches Copperforge. |

`AGENTFLOW_ADDR` and `AGENTFLOW_DATA_DIR` are fixed by the compose file (`:8080`, `/data`).

### Running without Docker

Docker Compose is the supported deployment. Outside a container the binary refuses to start, so the database, repositories and API keys never end up somewhere unplanned. For local use on your own machine, `AGENTFLOW_ALLOW_NATIVE=true` lifts that guard. With Go 1.27 or newer:

```sh
(cd app && CGO_ENABLED=0 go build -trimpath -o /tmp/copperforge ./cmd/copperforge)
AGENTFLOW_ALLOW_NATIVE=true AGENTFLOW_ADMIN_PASSWORD='a long password' /tmp/copperforge
```

Running natively changes two defaults, and the variables above still override them:

| Variable | Native default |
|---|---|
| `AGENTFLOW_ADDR` | `127.0.0.1:8080` (loopback only, like the compose file's published port) |
| `AGENTFLOW_DATA_DIR` | `$XDG_DATA_HOME/copperforge`, else `~/.local/share/copperforge` on Linux; `~/Library/Application Support/copperforge` on macOS; `%AppData%\copperforge` on Windows (created with mode 0700) |

None of the container hardening applies here: the process runs as your user, with your file system and network. Keep it on loopback, or put it behind a TLS proxy as described below before exposing it. `copperforge version` prints the build's version.

### Generating a password hash

```sh
docker compose -f docker/compose.yaml run --rm --no-deps -T agentflow hash-password
# type the password, press Enter; copy the $2a$… line into .env with every $ doubled
```

### Proxy on another machine

`compose.yaml` publishes the port on `127.0.0.1` only. If your proxy runs elsewhere, set `AGENTFLOW_BIND_ADDR=0.0.0.0` in `docker/.env` and firewall the port so only the proxy can reach it (Docker-published ports bypass ufw; use the `DOCKER-USER` iptables chain or an external firewall). Copperforge trusts `X-Forwarded-*` and `X-Real-IP` headers, because the proxy is the only expected client.

### Runner service

The **runner** service (the same image started as `copperforge runner`, compose profile `sandbox`, a legacy name) builds the [coppersmith node agent](usage/nodes.md#add-a-node) for amd64 and arm64 the first time a node is added after each Copperforge version: a short-lived Go container (`AGENTFLOW_RUNNER_BUILD_IMAGE`, pinned by digest) compiles it from source Copperforge sends, and the result is cached in `/data/coppersmith`. It is the only service with access to Docker; Copperforge reaches it over HTTP with a shared token. Its API serves only the health check and that build.

To set it up, add to `docker/.env`:

```sh
COMPOSE_PROFILES=sandbox                        # starts the runner service
AGENTFLOW_RUNNER_URL=http://runner:8090
AGENTFLOW_RUNNER_TOKEN=<openssl rand -hex 32>   # the same value reaches both services
AGENTFLOW_DOCKER_GID=<stat -c %g /var/run/docker.sock>
```

| Variable (runner) | Default | Description |
|---|---|---|
| `AGENTFLOW_DOCKER_GID` | `0` | Group that owns the Docker socket (compose `group_add`). |
| `AGENTFLOW_DOCKER_SOCKET` | `/var/run/docker.sock` | Host path of the socket mounted into the runner. For rootless Docker, `/run/user/<uid>/docker.sock` (and that user's group). |
| `AGENTFLOW_RUNNER_MAX_SANDBOXES` | `4` | Agent builds at a time (a legacy name). |
| `AGENTFLOW_RUNNER_CPUS`, `AGENTFLOW_RUNNER_MEMORY_MB`, `AGENTFLOW_RUNNER_PIDS` | `2`, `2048`, `512` | Limits of the build container. |
| `AGENTFLOW_RUNNER_BUILD_IMAGE` | (empty: golang:1.27-alpine by digest) | The Go image the agent is built in. |

Security notes:

- **Access to the Docker socket is root-equivalent on the host.** Only the runner has it, and it only creates build containers from its fixed template. A rootless Docker or Podman daemon limits the damage of a runner compromise.
- Copperforge and the runner must share a network. If you run Copperforge with `network_mode: host`, it cannot resolve `runner`: publish the runner on loopback (`ports: ["127.0.0.1:8090:8090"]`) and set `AGENTFLOW_RUNNER_URL=http://127.0.0.1:8090`.

## Reverse proxy

These requirements apply to any proxy:

1. Forward `X-Forwarded-Proto` (secure cookies, webhook URLs) and the original `Host` (or set `AGENTFLOW_BASE_URL`).
2. **Do not buffer** `/runs/{id}/events`. It is a Server-Sent Events stream. Copperforge already sends `X-Accel-Buffering: no`, but some proxies need explicit settings.
3. Allow long-lived responses on that path, or at least longer than 30 seconds. The stream sends a keep-alive or snapshot every 5 seconds.
4. If you use [nodes](usage/nodes.md#add-a-node), pass **WebSocket upgrades** on `/agent/connect` and allow the connection to stay open for days (the server pings every 30 seconds), and on `/nodes/<id>/shell/ws` (node terminals, open up to 15 idle minutes). The other `/agent/` paths (install script, binary download, enrollment) are plain HTTPS and must be reachable from your servers.
5. If your proxy adds a login of its own and you use the [MCP server](usage/mcp.md#set-it-up), let `/mcp` through without it: Copperforge checks the bearer token there itself.

### Caddy

```caddy
agentflow.example.com {
	reverse_proxy 127.0.0.1:8080 {
		flush_interval -1
	}
}
```

Caddy sets `X-Forwarded-Proto` and preserves `Host` by default. `flush_interval -1` disables response buffering. Caddy passes WebSocket upgrades (node agents) without extra settings.

### nginx

```nginx
server {
    listen 443 ssl http2;
    server_name agentflow.example.com;
    # ssl_certificate ...; ssl_certificate_key ...;

    client_max_body_size 26m;   # file uploads to dev and prod are at most 25 MB

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }

    # Live run output (Server-Sent Events)
    location ~ ^/runs/\d+/events$ {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 1h;
    }

    # Node agents: a long-lived WebSocket
    location = /agent/connect {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout 1d;
    }

    # Node terminals: a WebSocket from the browser
    location ~ ^/nodes/\d+/shell/ws$ {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_read_timeout 1h;
    }
}
```

### Traefik (labels)

```yaml
services:
  agentflow:
    labels:
      - traefik.enable=true
      - traefik.http.routers.agentflow.rule=Host(`agentflow.example.com`)
      - traefik.http.routers.agentflow.entrypoints=websecure
      - traefik.http.routers.agentflow.tls.certresolver=letsencrypt
      - traefik.http.services.agentflow.loadbalancer.server.port=8080
```

Traefik streams SSE without extra settings. When Copperforge joins Traefik's network, the published port is not needed.

## Operations

| Task | Command |
|---|---|
| Logs | `docker compose -f docker/compose.yaml logs -f agentflow` |
| Restart | `docker compose -f docker/compose.yaml restart agentflow` |
| Upgrade | `git pull && docker compose -f docker/compose.yaml up -d --build` |
| Health | `curl -fsS http://127.0.0.1:8080/healthz` (also used by the container `HEALTHCHECK`) |

### Admin console

`scripts/manage.py` (Python 3, stdlib only; run it on the host as a user who can use Docker) wraps these tasks in a terminal console: live status (containers and health, `/healthz`, the image, the checkout against its upstream branch, the host updater), and actions that run on the plain terminal and come back to it:

| Action | What it runs |
|---|---|
| Start / enable, Stop / disable | `docker compose up -d` (waits for `/healthz`), `docker compose stop`. With `restart: unless-stopped` a started stack comes back after reboots and a stopped one stays down. |
| Restart, Rebuild from checkout, Logs | `docker compose restart agentflow`, `docker/up.sh`, `docker compose logs -f` |
| Edit configuration | `$VISUAL`/`$EDITOR docker/.env` (created from the example if missing) |
| Check for updates, Update and rebuild | the host updater's fixed steps on the terminal: `git fetch`, the new commits, then `git merge --ff-only <the commit shown>` and `docker/up.sh` after you confirm. Never a reset or a push; it stops when local commits or modified files are in the way. |
| Host updater on/off, log | `docker/updater.py --install` or `systemctl --user enable\|disable --now copperforge-updater`, `journalctl` |
| Export / Import instance | the [instance export](#backups) through Copperforge's own endpoints, signed in as an administrator: export into `~/copperforge-backups/` (mode 600); import after you type `import`, then it waits for the restart that applies it |
| Reset | offers an export, then `docker/reset.sh` (which asks you to type `reset`) |

Each action is also a command, for scripts and SSH sessions: `scripts/manage.py status`, `start`, `stop`, `restart`, `rebuild`, `logs`, `check`, `update`, `export [path]`, `import <file>`, `reset`, `config`, `updater on|off|install|logs` (`--help` lists them). `--dry-run` prints the commands and requests instead of running them, `--yes` answers the y/N questions (typed confirmations still ask), `--url` points at another address than the local container and `--user` signs in as another administrator. The administrator password and the export passphrase are read from the terminal only, never from arguments or `docker/.env`.

**Restarts are safe.** A run interrupted by a restart or upgrade is re-queued on start and resumes from its first unfinished step. The step that was streaming is re-run from scratch.

### Updating Copperforge

**Settings → Copperforge updates** updates Copperforge from the git checkout it is built from. Copperforge's image has no source, git or Docker access, so a small script on the host does the work: `docker/updater.py` (Python 3, stdlib only; needs `git` and `docker compose` for the user running it). It polls Copperforge over loopback and acts only on its requests:

- **Check for updates**: `git fetch` of the checkout's upstream remote, then it reports the commits between `HEAD` and the upstream branch (at most 100) and any locally modified tracked files.
- **Update and restart** (confirmed on the page): it fetches again, checks that the commit you were shown is on the upstream branch and a fast-forward of the checkout, runs `git merge --ff-only <that commit>` (never a reset or a push; local changes such as an edited `compose.yaml` are kept, and the update fails if a new commit changes the same file), then `docker compose -f docker/compose.yaml up -d --build`. The build runs the test suite, so a failing build leaves the running Copperforge untouched; the checkout has moved by then, so the next check offers **Rebuild and restart** of the checkout as it is (also offered when someone pulled on the host by hand). The output is shown on the page; when the rebuilt Copperforge answers `/healthz`, the update is marked done. Runs in progress resume after the restart.

Setup, once:

```sh
echo "AGENTFLOW_UPDATER_TOKEN=$(openssl rand -hex 32)" >> docker/.env
docker compose -f docker/compose.yaml up -d      # Copperforge reads the token
docker/updater.py --install                      # systemd user service copperforge-updater
loginctl enable-linger "$USER"                    # keep it running when you log out
```

The updater uses your git credentials and your compose files. It runs git without a terminal (`GIT_TERMINAL_PROMPT=0`, SSH in batch mode, 2-minute timeout), so the key or credential helper must work without a prompt. Checks and updates are only offered while the updater is polling. `/updater/` needs to be reachable only from the host's loopback: you can block it at the reverse proxy. Run it as the user who owns the checkout and can use Docker. Logs: `journalctl --user -u copperforge-updater -f`. Without systemd, run `docker/updater.py` in the foreground (or under any supervisor). Anyone with the updater token can see and report the update state but cannot choose what is run: the updater only fetches, fast-forwards to a commit an administrator confirmed and rebuilds.

### Backups

**From the UI.** **Settings → Export and import** downloads the whole instance (the database, with every setting, credential and the run history, plus all project repositories) as one `.tar.gz` encrypted with a passphrase you choose (scrypt key, AES-256-GCM in authenticated chunks, file name `copperforge-<date>.tar.gz.enc`). The export takes a consistent database snapshot (`VACUUM INTO`) and copies each repository under its lock into a temporary directory in the volume (so a slow download never holds up a project's git work; the volume needs room for the largest repository plus the database copy), so the instance keeps running; a run that is committing at that moment may be missing its last commit. Not included: `docker/.env` (environment settings, the admin password, an `ANTHROPIC_API_KEY` from the environment) and the coppersmith build cache, which is rebuilt on demand.

**Import** on the same card uploads such a file into any Copperforge of the same or a newer version (an older one refuses an export from a newer schema). The upload is decrypted, extracted beside the live data (`/data/restore-staging`) and checked (passphrase, completeness, SQLite integrity, schema version); if anything fails, nothing changes. A good import becomes `/data/restore-pending`, and Copperforge shuts down; the compose restart policy (`unless-stopped`) starts it again, and before it opens the database it moves the current database (with its WAL files) and repositories to `/data/restore-previous` (replacing an older copy) and puts the imported ones in place. A native install has no restart policy: start it again yourself. Sessions are not restored, so everyone signs in again; runs that were running in the export resume like after any restart. Delete `/data/restore-previous` once the restored instance looks right. A waiting import can be canceled on the Settings page until the restart.

Uploads up to 64 GiB are accepted, but your reverse proxy also limits request bodies (nginx's `client_max_body_size` is 1 MiB by default): raise it for `/settings/backup/import`, or the import fails with 413. The import's file field must come last in the form (the browser form does this), since the server streams it.

**From the host**: all state is in the `agentflow-data` volume: `/data/agentflow.db` plus its WAL files, and the project git repositories in `/data/repos`. For a consistent copy, stop the container briefly:

```sh
docker compose -f docker/compose.yaml stop agentflow
docker run --rm -v agentflow_agentflow-data:/data -v "$PWD":/backup alpine \
  tar czf /backup/agentflow-$(date +%F).tgz -C /data .
docker compose -f docker/compose.yaml start agentflow
```

To restore, stop the service, extract the archive into the volume the same way (`tar xzf … -C /data`), and start it again. The volume name is `<project>_agentflow-data`; the compose project is named `agentflow`.

### Getting a local repository out

Projects without a remote keep their git repository at `/data/repos/project-<id>.git` in the volume (the project page shows the path). The runtime image has no shell or git, so clone it with a throwaway git container:

```sh
docker run --rm --entrypoint sh -v agentflow_agentflow-data:/data:ro -v "$PWD":/out alpine/git -c \
  "git config --global --add safe.directory '*' && git clone /data/repos/project-1.git /out/project-1 && chown -R $(id -u):$(id -g) /out/project-1"
cd project-1 && git branch -r        # origin/agentflow/run-<id> …
```

To pick up later runs, fetch the same way:

```sh
docker run --rm --entrypoint sh -v agentflow_agentflow-data:/data:ro -v "$PWD":/out alpine/git -c \
  "git config --global --add safe.directory '*' && git -C /out/project-1 fetch -q && chown -R $(id -u):$(id -g) /out/project-1"
```

Or give the project a remote URL with pushing allowed, and push reviewed runs to your git server from their run pages (each push is confirmed; nothing is pushed automatically unless you turn on the project's automatic sync).

### Outbound access

To fetch from and push to project remotes, the container needs outbound HTTPS (port 443) or SSH (port 22, or your server's SSH port) access to your git server, besides `api.anthropic.com`.

Deployments (off by default) go to [nodes](usage/nodes.md#add-a-node): the node's agent connects out to Copperforge and downloads each release from it, so Copperforge needs no outbound SSH; it needs HTTP(S) to the health-check URLs you configure. They add no environment variables: an administrator turns them on under **Settings → Deployments** and per project on its **Deploy** tab.

### Security checklist

- Use a long admin password or a bcrypt hash, and keep `docker/.env` readable only by the deploying user (`chmod 600`).
- Serve only over HTTPS through the proxy, and leave `AGENTFLOW_COOKIE_SECURE=auto` or set it to `true`.
- Enable webhooks only on workflows that need them, and rotate a token if it leaks.
- Give project access tokens and deploy keys only the repository access they need (one repository, read and write code). They are stored unencrypted in the volume, like the API key.
- Deployments run only fixed scripts, as the unprivileged `coppersmith` user with rootless Docker on the node; root only opens the project's port in the node's firewall. Still, the deployed app runs whatever its repository holds, so only turn deployments on for projects whose dev branch you review before promoting.
- Prefer a rootless Docker daemon for the runner service.
- Set a spending limit for the API key in the Anthropic Console. Webhook-triggered runs consume tokens without anyone clicking a button, and Copperforge caps each workflow at 10 queued runs.
