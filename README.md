# Copperforge

A self-hosted web app that runs software-development workflows with Claude agents. Chain agents into pipelines per project, start them by hand, from tickets, on a schedule or from webhooks, watch the output live, and approve the steps that matter. Copperforge can then deploy the result to your own servers.

> **Public alpha: use at your own risk.** I make no guarantees about the security of this software. Read the [disclaimer](DISCLAIMER.md) first.

![A workflow: start a run, and its ordered steps](docs/images/workflow.png)

## Getting started

**You need**

- A Linux server (amd64 or arm64) with git and Docker Engine, including the Compose plugin 2.24 or newer
- Port 8080 free (`AGENTFLOW_PORT` changes it)
- An [Anthropic API key](https://console.anthropic.com/) with credit. Every run costs money: set a spending limit.

**Set it up**

```sh
git clone https://github.com/cfranklin-dev/copperforge.git
cd copperforge
cp docker/.env.example docker/.env
chmod 600 docker/.env
nano docker/.env     # set AGENTFLOW_ADMIN_PASSWORD and ANTHROPIC_API_KEY
./docker/up.sh       # builds, runs the tests and starts; the first time takes a few minutes
```

**First steps**

1. Open `http://127.0.0.1:8080` on the server. From another computer: `ssh -L 8080:127.0.0.1:8080 you@your-server`, then the same address.
2. Sign in with the user name left blank and your admin password.
3. Click the cog at the top right, then **Test connection & refresh models**.
4. Open **Projects → Hello World → Workflows → Hello world** and click **Run workflow**.

For anything but a first look, [put it behind an HTTPS reverse proxy](docs/deployment.md#reverse-proxy).

On a fresh server, `./scripts/install.sh` can do all of this for you, Docker included. It asks before it changes anything.

## What it does

- **Workflows.** Ordered steps with prompt templates, variables, conditions and human approval gates. Agents can read and change the repository, read issues and pull requests, and hand their results to later steps.
- **Git.** Every run is committed to its own branch in Copperforge's copy of the repository. You review, merge, revert and resolve conflicts in the browser. Nothing is pushed to your git server without your confirmation, unless you turn on automatic sync.
- **Triggers.** Webhooks for GitHub, Gitea, Forgejo and CI, schedules, and tickets from a portal where your users report bugs and ask for features.
- **New projects and imports.** Describe an app and have Claude plan and build the first version, or import an existing repository.
- **Deployments** (off by default). Promote dev to prod and deploy to your own Debian or Ubuntu servers, in rootless Docker, after an AI security review. With optional managed PostgreSQL and Cloudflare Tunnels.
- **Costs.** Token counts and estimated spend for every run, with spend caps per run and per project.
- **Chat and Claude Code.** Talk a project through with Claude, or work on it from Claude Code over MCP.
- **Operations.** Encrypted export and import, updates from the Settings page, run notifications, an audit log, colour themes.

The stack: Go and SQLite, server-rendered pages with htmx, no build step, one Docker container.

## Documentation

- [Using Copperforge](docs/usage.md): the user guide
- [Deployment and operations](docs/deployment.md): configuration, reverse proxies, updates, backups
- [Architecture](docs/architecture.md) and [security model](docs/architecture/security.md): how it works inside
- [Troubleshooting](docs/usage/troubleshooting.md)

[All documentation](docs/README.md)

## Updating

Export a backup first (**Settings → Export and import**): an update can't be undone. Then:

```sh
git pull && ./docker/up.sh
```

Or set up the [host updater](docs/deployment.md#updating-copperforge) once and update from the Settings page.

## Development

```
app/      the Go application (cmd/, internal/; templates and assets are embedded)
docker/   Dockerfile, compose.yaml, .env.example, start, reset and update scripts
scripts/  install.sh (guided install), manage.py (terminal console for the install)
docs/     documentation
```

With Go 1.27 or newer, from `app/`:

```sh
CGO_ENABLED=0 go test ./...   # no services or network needed
CGO_ENABLED=0 go vet ./...
gofmt -l .
```

Or in a container:

```sh
docker run --rm -e CGO_ENABLED=0 -v "$PWD/app":/src:ro -w /src golang:1.27-alpine go test ./...
```

The image build runs the tests too, so a failing test fails the build. Names such as `AGENTFLOW_*` and `agentflow/run-…` come from the app's earlier name and are kept so that existing installations keep working.
