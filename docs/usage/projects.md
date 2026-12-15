# Projects

A project describes one piece of software: its repository, its context and its settings. This page covers creating one and finding your way around it.

## Try the Hello World project

To try things out first, use the **Hello World** project created on first start (a deleted one is not recreated). It has no remote, so nothing leaves Copperforge. Its *Hello world* workflow has the Coder write a tiny hello world program (Python, or the language you type as the run input) with the repository tools, and a commit step saves it to the run branch: one short model call that exercises the live view, repository tools, commits and branches.

## New project wizard

![The new project form with the plan on the right](../images/new-project.png)

**Projects → New** walks you through a new app that Copperforge builds and deploys for you. **New (basic)** in the button's menu opens the plain form described below.

The form has two columns: the project and its deployment details on the left, Claude's plan (*Requirements and decisions*) and **Confirm and Build** on the right, kept in view while you scroll. On narrow screens the cards stack.

1. Fill in the **project name** and a **description** (what the app is for, who uses it, what it must do), then the **Deployment details**: optionally the **dev node** and **prod node** (the only usable node of a role is preselected), and the app's public **dev port** and **prod port**. The ports have no default: type one, or click **Random** for a port between 10000 and 32000 that is free on the picked node. A port another project publishes on that node, or the node's SSH port, is refused as soon as you enter it or pick the node.
2. **Plan with Claude**: Claude Sonnet 5.5 works out what the first version needs (a short summary and its requirements), **recommends the containers** that fit it, and asks the decisions it depends on as extra fields, like Claude Code does: pick an option (the recommended one first), or *Other* with your own answer. Change anything and click **Plan again with these answers** as often as you like; earlier answers are kept and sent along. Each planning call is billed to the API key and counted in the balance estimate.
   - **Containers**: after the first plan, *Claude's recommendation* is selected, with Claude's reason and a table of what it gives: for example the app built from its Dockerfile, a managed PostgreSQL database and a Redis cache. You can pick a plain preset instead: *App from Dockerfile* (with the **app port** inside the container) or *Static site (nginx)*. Only the app's main port is public, on your dev and prod ports; every other container is private to the project, whatever the recommendation asked for. A recommendation Copperforge cannot use (an invalid template, a PostgreSQL version it does not offer) is left out with the reason, and the presets remain. The managed database is created only if you keep a recommendation that has it. The choice becomes the project's container template when the project is created; change it later on the project's Docker tab.
   - **Public hostnames** (optional, shown when a Cloudflare API token is set under Settings → Cloudflare): a name (`@` for the domain itself) and domain per environment, routed to the app through that environment's node tunnel. The node's tunnel must be on (its Tunnels tab); the wizard checks the domain, that no other route or foreign DNS record uses the name and that the tunnel is on before creating anything. **Confirm and Build** then creates the DNS record and the route; the hostname answers once the app is deployed. A hostname that cannot be set up then does not stop the project: the message says so, and you can add it on the node's Tunnels tab.
   - **Skip the security review** (off by default): ticked, the project is saved with the Deploy tab's *Skip the security review* setting, so its first dev deployment and every later one go out without Claude Fable's review (an agent's own `deploy_dev` is still reviewed). Untick it on the project's Deploy tab to bring the review back.
3. Tick that the form is filled out correctly and click **Confirm and Build**. Copperforge creates the project (a local repository; add a remote later under Edit) with the specification as its first context, saves its deployment settings (with a node picked, deployments are turned on for the project), and starts its internal **Initial build** workflow: Claude Opus 5.5, through Copperforge's built-in app builder, writes the first version for the chosen containers (the specification lists them), then it is committed and merged into the dev branch without an approval gate.
   Your entries (Claude's plan and your answers too, but not the confirm box) are kept in this browser's local storage as you type: leave the page or reload it and the form comes back as you left it. **Clear form** at the top forgets them and starts over; creating the project forgets them too. They stay on this browser only, so press Clear on a shared computer.
4. The **setup page** (`/projects/<id>/setup`) follows the build and then the dev deployment the merge starts (a merge made by a run is reviewed for security problems by Claude Fable first). When the app runs it shows the link: the dev health check URL's address if you set one, otherwise the dev node's address and dev port. It says so when there is nothing to deploy to (no dev node, deployments off), and links the run or deployment when something failed or the review blocked it. Below, tick the **ticket portal users** who should get access to the project.

Deployments must be on for the instance (**Settings → Deployments**) for step 4; the wizard warns when they are off or when there is no dev node, and never turns the instance switch on, nor skips the review unless you tick *Skip the security review*.

## The basic form

A project describes the software the agents work on:

- **Repository URL** (optional) and **default branch**: where run output is saved (see [Saved run output](branches.md#saved-run-output)). Agents see them as text in prompts.
- **Remote access**: whether run branches, and the default branch after [merges](branches.md#merging-branches), may be pushed (each push is confirmed by you on the run page or the Branches tab; nothing is pushed automatically unless you turn on automatic sync on the Git configuration tab), and an access token (for HTTPS git, and for reading issues and pull requests through the forge API).
- **Context**: the most important field. Paste architecture notes, conventions, the tech stack, constraints, relevant code excerpts or an `AGENTS.md`, or let Claude write it (see below). The context is added to **every model call made for the project**: each workflow step gets it at the end of its agent's system prompt, inside `<project_context>` tags, and the chat includes it when the project is selected. A template can also place it in the prompt with `{{.Project.Context}}`; a step whose rendered prompt already contains the context does not get it a second time in the system prompt.
- **Tech preferences**: the language, framework, CSS, layout and other choices agents follow in this project's new code, where they differ from the ones in [Settings](settings.md#tech-preferences).
- **Made in Copperforge footer** (on by default, also for imported and wizard-built projects): workflow steps and project chats are asked to give the project's web app a small footer line, "Made in Copperforge", linking to the [Copperforge repository](https://github.com/cfranklin-dev/copperforge). Agents add it once, in the shared layout where there is one, and only to HTML pages, not to APIs, command-line tools or libraries. Tick *Leave out the "Made in Copperforge" footer* on the project's edit page, or in the new-project wizard before the first build, to stop asking for it; agents then no longer add it, but a footer already in the code stays until someone removes it. Existing apps get the footer the next time a run changes their pages.

## The Projects list

**Projects** lists every project and refreshes itself every 10 seconds. These are its standard columns:

| Column | Shows |
|---|---|
| **Health** | Whether prod and dev are online, stopped, turned off or not answering, with an alert when prod is down; and how many approvals the project needs, linked to [Approvals needed](monitoring.md#approvals-needed). |
| **Tunnel URLs**, **Local URLs** | The app's Cloudflare tunnel hostnames and its address on the local network, per environment, only while they answer. |
| **Agent action** | Each agent working right now with its latest action summary, linked to its run; otherwise the project's queued, running and paused runs. |
| **Tickets** | How many tickets are open, and a **+** button for a new ticket. |
| **Actions** | Icon buttons per environment, always in the same places: redeploy, [turn prod or dev off or on](deployments.md#turning-prod-or-dev-off), and troubleshoot a failed deployment or an app that does not answer. Point at one to see its name; each asks before it does anything. |

The **Columns** menu (the table icon above the list) chooses what you see: untick columns you don't need, or add **Repository**, **Branch** and **Workflows**. The choice is saved for your account; other administrators keep theirs. **Use the standard columns** goes back.

## The project page

### Addresses

Under the project's name, every tab lists where its app answers, prod first, then dev: each Cloudflare tunnel hostname routed to the environment's app (`https://<hostname>`), and its LAN address, the node's address (the one it enrolled from) with the environment's public port (`http://<address>:<port>`). The LAN address is left out when a *tunnel only* route closed that port on a node with its firewall on, and a dev stopped because it matches prod is marked as such. A deployment's page lists the same addresses for the environment it went to: *Deploying to* while it runs, *Deployed to* once it succeeded, so you can check the result in one click; a deployment to a node the environment no longer uses shows none.

A project's page has ten tabs, each with its own address so you can link to it:

| Tab | Address | Shows |
|---|---|---|
| **Info & Status** | `/projects/<id>` | Description, repository, branch, analysis status and context; **Agents at work**: each agent working right now as a chat bubble whose text is its latest action summary (sub-workflow runs included), refreshed every few seconds, then every queued, running or paused run with the step and agent it is on, plus the agents the project's workflows use; **Last major change**: the latest successful run (workflow, task, branch) with the start of its last agent step's output; a ticket count per status. |
| **Docs** | `/projects/<id>/docs` | The project's own documentation: **API** (every endpoint), **Administration** and **User guide**, read from `docs/copperforge/api.md`, `admin.md` and `user.md` on Copperforge's copy of the default branch (merges not yet pushed included) and rendered from a safe Markdown subset (raw HTML is shown as text, images are left out, only http/https/mailto links). Copperforge's built-in docs writer writes them; see [Project documentation](branches.md#project-documentation). **Regenerate docs** rewrites them now and publishes them without a branch to merge; **Update after every merge** (off by default) does it automatically. The tab lists the latest docs runs. |
| **Tickets** | `/projects/<id>/tickets` | The project's tickets, filterable by status, priority, type and age (last 24 hours, 7 or 30 days, or older than 30 days). |
| **Workflows** | `/projects/<id>/workflows` | Each workflow with its step count, status (the active run's status, else the last run's, else *idle*), last run and webhook state. |
| **Branches** | `/projects/<id>/branches` | Copperforge branches not yet merged into the default branch, with **Merge** and **Resolve…** buttons, the recent commits of the default branch with **Revert** buttons, commit IDs that open the commit's diff in a popup with an optional Claude Haiku summary, and for a project with a remote a confirmed **Push** of the merged default branch, and the current files of dev and prod with an upload form for each (see [Merging branches](branches.md#merging-branches)). |
| **.env** | `/projects/<id>/env` | The environment files of the prod and dev apps, with hidden values (see [The .env tab](deployments.md#the-env-tab)) |
| **Cost** | `/projects/<id>/cost` | Estimated spend on the project's model calls, its spend cap, and the most expensive tickets and runs (see [Costs](monitoring.md#costs)). |
| **Git configuration** | `/projects/<id>/git` | The repository panel: connection check, import, Claude analysis, zip downloads, access token, deploy key and pinned host key. |
| **Logs** | `/projects/<id>/logs` | The project's activity-log entries (runs, workflow and webhook changes, git settings, tickets, analyses), filterable by level, and its 20 most recent runs. |

> By default agents cannot read your repository: everything they know comes from the project context, the run input and earlier step outputs. A step with **Repository access** (see [Build a workflow](workflows.md#create-a-workflow)) and the chat can use repository tools.
