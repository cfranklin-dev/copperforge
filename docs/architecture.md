# Architecture

Copperforge is a single Go binary that serves a server-rendered web UI, runs workflow pipelines against the Anthropic API, and stores everything in one SQLite file. It runs only as a Docker Compose service behind your reverse proxy.

```
 Browser ── HTTPS ──▶ Reverse proxy ── HTTP ──▶ agentflow container (:8080)
 (htmx, Hyperscript,     (TLS, optional            │
  SSE extension)          SSO)                     ├─ web      net/http mux, html/template, auth, SSE
                                                   ├─ engine   worker pool, step execution, event broker
 CI / git forge ── POST /hooks/workflows/{id} ─────┤
                                                   ├─ llm      anthropic-sdk-go/v2 (streaming)
                                                   └─ store    SQLite (WAL) on the /data volume
                                                               │
                                                               ▼
                                                     Anthropic Messages API
```

## In depth

- [Run engine](architecture/runs.md): claiming, execution, live output
- [Anthropic integration, chat and tools](architecture/models.md): requests, prompts, caching, tool loops
- [Project repositories](architecture/repositories.md): run branches, merging, pushing, importing
- [Deployments](architecture/deployments.md): the pipeline, container templates, managed PostgreSQL
- [Nodes](architecture/nodes.md): the coppersmith agent, its protocol, tunnels
- [Security model](architecture/security.md)
- [MCP server internals](architecture/mcp.md)

This page covers the rest. Packages are named relative to `app/internal/`.

## Repository layout

```
docker/            Dockerfile, compose.yaml, .env.example
app/               Go module (module name "copperforge")
  cmd/copperforge/ entry point: serve | runner | healthcheck | hash-password
  internal/
    config/        environment configuration
    container/     container detection (the app refuses to run outside one unless AGENTFLOW_ALLOW_NATIVE=true)
    db/            SQLite connection pools and embedded migrations
    store/         typed data access (projects, agents, workflows, runs, settings, sessions, events)
    llm/           Anthropic client, model catalog, error descriptions; llmtest fake
    prompt/        step prompt templates (text/template)
    engine/        run execution, approval gates, live event broker
    gitrepo/       per-project git repositories (go-git): run commits, confirmed pushes, deploy keys, repository tools
    forge/         issue and pull request tools over the GitHub and Gitea/Forgejo REST APIs
    sandbox/       the runner service: its API (node agent builds), Docker backend and client
    deploy/        deployments: security review, node scripts, verification, troubleshooting, managed PostgreSQL, tunnels
    seed/          built-in agents, workflow blueprints and the shared quick workflows
    chat/          chat page: embedded per-model system prompts, live reply buffer
    web/           handlers, middleware, templates and static assets (embedded)
docs/              this documentation
```

## Domain model

| Entity | Purpose |
|---|---|
| **Project** | The software being worked on: repository URL, default branch, long-form *context* (architecture notes, conventions) injected into prompts, and git credentials (push flag, HTTPS token or generated SSH deploy key, pinned host key). |
| **Agent** | A reusable Claude configuration: model, effort, max output tokens, system prompt. |
| **Workflow** | An ordered list of **steps** belonging to a project, plus named **variables** with defaults and optional choices. Each step pairs an agent with a prompt template, can require human approval and can carry a *condition* (a template expression) that skips it when false. |
| **Run** | One execution of a workflow with an *input* (a task, an issue, a push summary) and resolved variable values. Runs snapshot their steps into **run steps**. |
| **Event** | Audit and activity log entry. |
| **Setting / Session** | Key/value settings (stored API key, default model, fallbacks) and login sessions. |

### Built-in agents and shared workflows

Copperforge ships two built-in agents, the **Coder** and the **Summarizer** (`seed.BuiltinAgents`, `agents.builtin`). `seed.Install` runs at every start: `store.EnsureBuiltinAgent` re-applies each one's name, role, prompt and base modules from code while keeping the administrator's model, effort and max tokens, and `store.ReworkAgentsOnce` (once, flag `agents_rework_v122`) moves the steps of every other agent to them (Release Writer → Summarizer, the rest → Coder) and deletes those agents; chats fall back to their model through the `ON DELETE SET NULL` key. Runs are unaffected because they execute from snapshots. The store enforces the lock: `UpdateAgent` keeps a built-in's fixed fields and `DeleteAgent` returns `ErrBuiltinAgent`. Administrators can still create agents. Blueprints name only built-in agents by key, so they always resolve. Model calls behind buttons and autofills (analysis, autofills, the deployment review and troubleshooting, commit summaries, ticket helpers) use fixed models with prompts in code. So do *Resolve merge conflict* and *Update docs*, which are **internal workflows** (`global_key` `resolve`/`docs`): their model step names a profile (`workflow_steps.builtin`, package `profile`: model, effort, max tokens, base modules, system prompt) instead of an agent, `createRun` snapshots it into `run_steps` exactly like an agent, and they are hidden from `ListWorkflows` (`GlobalWorkflow` finds them), locked like the shared workflows, and cannot be cloned or exported. `Server.ensureInternal` creates them (Resolve on first use; docs at project creation and on Regenerate) and the startup sync only adopts a project's existing same-named workflow, so projects without docs runs don't start getting them.

*Quick bug fix* and *Quick feature* are **global workflows** (`seed.GlobalWorkflows`): every project has one row per key (`workflows.global_key`, unique per project) so runs, triggers, webhooks, schedules and spend caps stay per project. `Server.ensureGlobalWorkflows` (startup sync and project creation) creates a missing row once, adopting the project's unedited copy of an earlier version (same step names, kinds and templates, agents ignored) so its runs and triggers stay, otherwise adding a new row (renamed "(built-in)" if an edited copy holds the name) and mapping its ticket type if the project has no mapping for it. Every sync also restores the steps, name and description from code. The rows cannot be edited (only the spend cap) or deleted; `workflows.disabled` makes `createRun` and `CreateRerun` refuse with `ErrWorkflowDisabled`, so every way of starting a run (manual, rerun, webhook, schedule, ticket trigger) stops. Sync never re-enables a row or re-adds a removed trigger.

### New project wizard

`web/project_wizard.go` and `project_setup.go`. The planner is a fixed-model call (Claude Sonnet, no tools, structured output, base prompt with the cached prefix, no project context because there is no project yet); its reply is parsed strictly by `parsePlan` (question rules shared with the ticket interpreter) and travels through the form as a hidden JSON field in the reply's own shape, which is parsed again on every post. The ports, nodes, hostnames and whether deployments are on come only from the administrator's fields. Deployment details (`web/project_wizard_deploy.go`): the planner's schema also asks for `containers` (a summary and a complete `compose.Template` in `wizardTemplateSchema`, a reduced all-required schema: structured outputs allow at most 24 optional parameters per request, which `templateSchema` exceeds; `TestPlanSchemaLimits` guards it); `parsePlanContainers` decodes it strictly, replaces a `static` service with the preset's own, refuses PostgreSQL versions not offered and validates it with ports applied, and an unusable one is dropped with its reason (the plan stays, the presets remain). The administrator picks Claude's recommendation or the *App from Dockerfile* / *Static site* preset; that choice plus the confirm box is the approval (not a Docker-tab proposal). `applyWizardPorts` makes exactly one port public, the recommendation's primary (else first public, else first TCP) port, on the administrator's dev/prod ports, and every other port private; it runs at render and build time, never stored in the plan. The template is saved with `SaveContainerTemplate` (which syncs the deployment columns, so a kept recommendation with PostgreSQL turns the managed database on) without committing the compose files, so creating the project starts no `afterMerge`. Optional hostnames (shown with a Cloudflare token) are checked before `CreateProject` (`checkWizardHosts`: valid name, the account's zone, a node with its tunnel `on`, not routed already, no DNS record Copperforge did not create) and created after the deploy settings are saved (`addWizardRoutes`: `EnsureCNAME`, `SaveRoute`, `pushIngress`); a failure there is reported in the flash and does not stop the build. Its usage goes to `project_plans` and counts in `UsageSince`. *Confirm and Build* validates everything (including `CheckDeployNodes`) before `CreateProject`, saves the deploy config before creating the run (so the build gets the `<deployment>` note) and starts the internal **Initial build** workflow (`store.GlobalBuild`, `seed.BuildBlueprint`: the `profile.Build` step with write access, commit, merge; no approval). The specification is the run input and the project's first context; the context refresh after the merge replaces the latter. The *Skip the security review* box sets `DeployConfig.SkipReview` in the saved config, the same setting as the Deploy tab's (logged as a warning event); the pipeline still reviews `TriggerDevAgent` deploys. The browser keeps the form's entries: `static/js/wizard.js` saves the form's fields except `csrf_token` and `confirm` to `localStorage` on every input and after every re-render, and a fresh `GET /projects/new` (`wizardView.Restore`, `data-wizard-restore`) posts them to `POST /projects/new/form`, which re-renders the whole form, the plan re-parsed like any other post; *Clear form* and a successful build (an `HX-Location` reply) remove them. The setup page derives its state from the build run and the newest dev deployment since it ended. `project_deployments.dev_port` (0 = `static_port`) gives the dev node its own public port; `DeployConfig.PortFor(env)` is used by the pipeline, `NodeApps` (firewall ports) and `CheckDeployNodes`.

### Updates

`web/updater.go`, `docker/updater.py`. The container cannot rebuild itself, so the host updater polls `GET /updater/poll` and posts `POST /updater/report` with `X-Updater-Token` (`AGENTFLOW_UPDATER_TOKEN`, constant-time compare; `/updater/*` is public and CSRF-exempt and authenticates itself). The state (`settings.update_state`, JSON) survives the restart: `check` → `checking` (handed out once) → `checked` (commits, dirty files) → `update` (the confirmed upstream commit) → `updating` → `done`/`failed`; a pending state older than 30 minutes counts as failed. Reports are validated (40-hex commits, branch names, caps) and shown escaped. The updater fast-forwards only to the confirmed commit when it is on the upstream branch, then runs `docker compose up -d --build`.

## Request flow

1. **Middleware** (outermost first): panic recovery → request logging → security headers (strict CSP) → 2 MiB body limit (higher for a few upload paths, `limitBody`) → authentication and CSRF.
2. **Routing** uses the Go 1.22+ `net/http` pattern mux (`GET /runs/{id}`), with no framework.
3. **Rendering**: each page template is parsed together with the layout, the shared partials and its own parts in `pages/<page>/` (the project page keeps one file per tab there). Full navigations render the layout. htmx fragment requests render a named block (for example `steps` or `run-panel`), and templates render into a buffer first, so a template error never sends a half-written page.
4. **Navigation** is boosted with `hx-boost`. After a successful POST, handlers answer htmx requests with `HX-Location` (an AJAX navigation that keeps history) and other requests with `303 See Other`. Validation errors return `422` with the re-rendered form; htmx is configured to swap 4xx responses.

## Persistence

- **Driver**: `modernc.org/sqlite` (pure Go, `CGO_ENABLED=0`, so the binary is static and the runtime image is distroless).
- **Two pools on one file**: a single-connection **writer** (`_txlock=immediate`) serialises all writes, and a read-only **reader** pool serves concurrent reads under **WAL**. `busy_timeout`, `foreign_keys` and `synchronous=NORMAL` are set on every connection through the DSN. Together these avoid `SQLITE_BUSY` between the web handlers and the engine.
- **Migrations** are embedded SQL files applied in order inside transactions and tracked in `schema_migrations`.
- **Git repositories** live next to the database in the same volume (`/data/repos`), so one volume backup covers everything.
- **Project logs**: `events.project_id` links an activity-log entry to a project. `AddEvent` fills it from the run for run events, and `AddProjectEvent` sets it for project-scoped changes. Deleting a project sets it to NULL, so the global log keeps the entry.
- **Forgejo**: `settings` keys `forgejo_url`, `forgejo_token` and `forgejo_mirror_tickets`. `tickets.forge_repo`, `forge_issue`, `forge_url` and `forge_error` record the mirrored issue and the last sync failure.
- **Users and tickets**: `users`, `project_members` (user ↔ project), `tickets` (project, submitter, title, body, type, priority, status) and `ticket_comments`; `sessions.user_id` is NULL for the administrator. `ticket_triggers` maps (project, ticket type) to a workflow of that project; deleting either removes the mapping. Deleting a user keeps their tickets without an owner; deleting a project deletes its tickets.
- **Instance export/import** (package `backup`, `web/backup.go`): an export is a tar.gz (`manifest.json`, a `VACUUM INTO` snapshot of the database taken on a connection of its own, since the reader pool is query-only and the writer would stall writes, and `repos/project-<id>.git/`, each copied to a data-dir temp directory under its repository's lock and archived from there) encrypted with a passphrase: scrypt-derived AES-256-GCM over 64 KiB chunks whose nonce holds the chunk index and a final flag, with the header as additional data, so truncation, reordering and header edits fail. An import never touches live data: it streams the upload (CSRF in the htmx header, so the multipart body is not spooled to the tmpfs `/tmp`) into `restore-staging`, accepts only the manifest, the database and regular files/dirs under `repos/project-<id>.git/`, runs `db.PrepareRestore` (integrity check, schema not newer than this build, sessions cleared) and renames it to `restore-pending`. The server then stops itself (`Server.SetRestart`); `backup.ApplyPending` in `serve`, before `db.Open`, moves the old database with its `-wal`/`-shm` (a stale WAL would be replayed onto the restored file) and repositories to `restore-previous` and the new ones in, resumably after a crash (markers in the pending directory; it is renamed to `restore-done` before deletion, and a pending directory without a database is refused rather than applied). Imports take the CSRF token from the header only, so the multipart body is never parsed for it.
- **Managed PostgreSQL** (migration 0054): `project_deployments.db_enabled`/`db_major` and `db_backups` (project, env, node, time, error, detail; the last nightly backup per project and environment). Copperforge stores no database secret and no dump: the data, password and backups stay on the nodes; a dump made for download waits at most 30 minutes in a temp directory of the data volume. Instance exports carry the settings and backup status with the database snapshot, nothing else.
- **Diagnostics export** (`web/diagnostics.go`, package `logbuf`): `serve` tees its JSON log into an in-memory ring of the last 5,000 lines (`logbuf.Ring`, lines capped at 16 KiB); `POST /settings/diagnostics` (admin, `confirm=yes`) streams a tar.gz of that log, recent events/runs/deployments and per-node state, plus, for connected nodes, the fixed `deploy.Diagnostics` run through `Pipeline.NodeChecks` (app execs as coppersmith, no new agent message) and the monitored-log snapshot. Every file goes through `deploy.Scrub` with `store.KnownSecrets` (every stored secret column and setting) and the env API key; a new secret column must be added to `KnownSecrets`.
- An hourly maintenance task purges expired sessions and trims the activity log to 10,000 entries.

## Front end

**Colour themes** (package `theme`, `web/themes.go`, migration 0066): `app.css` (a generated mydamncss base followed by Copperforge's own components) draws only with the `--damn-*` variables, and a theme is a second stylesheet (`/themes/<key>.css?v=<hash>`, signed-in people only) that sets them, because the CSP forbids inline styles. The choice is `users.theme` (the built-in administrator's is a setting); no choice means Copperforge's own colours. Imported files are parsed strictly: known fields, `#rrggbb` colours and minimum contrasts, so a theme can neither carry CSS nor make the interface unreadable. The picker's form is a full page load, since htmx keeps the page's `<head>`.

- **htmx 2** for boosted navigation, partial updates (step editor, run controls, settings test, webhook panel) and polling (dashboard, run list, activity).
- **htmx SSE extension** for live run output.
- **Hyperscript** for small client behaviours: the mobile nav toggle, closing the nav's Engineer and Monitor menus (native `<details>`) on an outside click, inserting template variables at the cursor, copy-to-clipboard buttons, and toast notifications triggered by `HX-Trigger` response headers.
- All three libraries are **vendored** (see `app/internal/web/static/js/vendor/VERSIONS`) and served with content-hashed URLs, so the UI makes no external requests and passes a strict CSP.
- **Fonts**: Source Sans 3 (text), Source Serif 4 (headings) and Source Code Pro (code) are vendored as variable woff2 files in `app/internal/web/static/fonts/` (OFL; versions in `fonts/VERSIONS`) and loaded with `@font-face` from `app.css`; each stack falls back to system fonts.
- One CSS file without a framework: fluid grid, wrapping flex rows, horizontally scrollable tables, `pre-wrap` output with `overflow-wrap: anywhere`, a collapsible nav below 720 px (icon links for the dashboard, settings and chat; Agents and Workflows under Engineer, Runs and Activity under Monitor), solid colours with no gradients, one square-cornered shape for every button, a page width of 76 rem that widens to 112 rem from 1280 px, and dark mode through `prefers-color-scheme`. It has been checked at 375 px with no horizontal scrolling.

## Testing

`go test ./...` runs during the Docker image build, so a failing test fails the build. Coverage includes:

- migrations, every store operation, and run state transitions
- prompt template rendering and validation, including the built-in blueprints
- the Anthropic client against a fake HTTP API (request shape, model-conditional parameters, streaming, error mapping)
- the engine with a fake LLM: chaining, failure, refusal, truncation, cancel, approval, retry, resume after restart, shutdown
- HTTP handlers: auth, CSRF, throttling, every CRUD flow, SSE framing and escaping, webhooks (token, bearer, HMAC, payload parsing, queue cap)
