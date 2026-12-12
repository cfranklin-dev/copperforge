# Using Copperforge

Copperforge chains Claude-powered **agents** into **workflows** for a **project**, then runs them by hand, from tickets, on a schedule or from webhooks. A run might plan a change, implement it, review it and write release notes. Each step's output feeds the next, and you approve the steps that matter.

![A workflow: start a run, and its ordered steps](images/workflow.png)

## First steps

1. [Add your Anthropic API key](usage/settings.md) and click *Test connection & refresh models*.
2. Run the *Hello world* workflow of the [Hello World project](usage/projects.md#try-the-hello-world-project). It makes one short model call and pushes nothing.
3. [Create a project](usage/projects.md#new-project-wizard) for a new app, or [import a repository](usage/importing.md) you already have.
4. [Build a workflow](usage/workflows.md), or use the built-in *Quick bug fix* and *Quick feature*.
5. [Run it](usage/runs.md), read the result, then merge it on the [Branches tab](usage/branches.md#merging-branches).

## Words used here

| Word | Meaning |
|---|---|
| **Project** | One codebase: repository, credentials, and the *context* every model call gets |
| **Agent** | A Claude configuration: model, effort, output limit, system prompt |
| **Workflow** | Ordered steps plus variables, belonging to a project |
| **Step** | One thing a workflow does: call an agent, commit, merge, close a ticket, or run other workflows |
| **Run** | One execution of a workflow, with its own branch `agentflow/run-<id>` |
| **Node** | One of your servers, running the coppersmith agent, that apps are deployed to |
| **Dev and prod** | A project's default branch, and the branch you promote it to |

## All pages

**Projects**

- [Projects](usage/projects.md): the new-project wizard, the basic form, the project page
- [Importing and reconciling repositories](usage/importing.md)
- [Git, branches and project docs](usage/branches.md): saved output, merging, conflicts, pushing, reverting, credentials
- [Deployments and containers](usage/deployments.md): dev and prod, the Docker tab, managed PostgreSQL, the security review

**Agents and workflows**

- [Agents](usage/agents.md)
- [Workflows](usage/workflows.md): steps, templates, variables, conditions, export and import
- [Tools for agent steps](usage/agent-tools.md): repository, issues, dev node, downloads, test containers
- [Runs](usage/runs.md): live output, approvals, retry, rerun
- [Webhooks and schedules](usage/triggers.md)

**Running Copperforge**

- [Settings and the API key](usage/settings.md)
- [Chat, costs and monitoring](usage/monitoring.md): spend caps, notifications, the activity log
- [Ticket portal](usage/tickets.md) and the workflows tickets start
- [Nodes](usage/nodes.md): servers, terminal, logs, Cloudflare Tunnels
- [Forgejo integration](usage/forgejo.md)
- [Use Copperforge from Claude Code](usage/mcp.md) (MCP server)
- [Updating, backups and diagnostics](usage/instance.md)
- [Colour themes](usage/themes.md)
- [Troubleshooting](usage/troubleshooting.md)
