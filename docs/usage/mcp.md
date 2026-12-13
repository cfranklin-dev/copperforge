# Use Copperforge from Claude Code

The MCP server gives Claude Code, or another MCP client, access to your projects.

## Set it up

Claude Code, or another MCP client, can work on your projects through Copperforge: read a project's context, code, tickets and runs, and act on them. The server is off until an administrator turns it on.

1. On **Settings**, in the *Claude Code (MCP server)* card, press **Turn on**.
2. Name a token (for example after the computer it is for) and press **Create token**.
3. Copy the command shown and run it in a terminal. The token is shown once; make a new one if you lose it.

```sh
claude mcp add --transport http --scope user copperforge https://copperforge.example.com/mcp --header "Authorization: Bearer cfmcp_…"
```

Then ask for what you need, for example "get the Copperforge context for this repo and work on ticket 12" or "have Copperforge fix this with the Quick bug fix workflow". Claude finds the project by name, ID or the checkout's git remote URL.

| For | Tools |
|---|---|
| Context | `list_projects`, `get_project` (context, deployment, addresses, workflows, open tickets, recent runs) |
| Code | `list_files`, `read_file`, `search_files` on dev, prod or an `agentflow/…` branch; `commit_files` commits to a separate `agentflow/mcp-<name>` branch |
| Tickets | `list_tickets`, `get_ticket`, `create_ticket`, `update_ticket`, `comment_ticket`, `start_ticket_work` |
| Agents | `start_run`, `list_runs`, `get_run`, `approve_run`, `reject_run`, `cancel_run`, `retry_run`, `push_run` |
| Branches | `list_branches`, `get_commit`, `merge_branch`, `revert_commit`, `push_dev` |
| Deployments | `list_deployments`, `get_deployment`, `deploy_dev`, `promote`, `deploy_prod`, `cancel_deployment` |

It also offers two prompts, `/mcp__copperforge__project` (load a project's context) and `/mcp__copperforge__ticket` (work on a ticket), and every project's context as a resource to attach with `@`.

Good to know:

- A token can do all of the above, including releasing to production, as the administrator who made it. Keep it like a password, and revoke it on Settings when it is no longer needed. It stops working at once when its owner is no longer an administrator.
- Claude Code asks before it uses a tool unless you allow it. Keep that question for the tools that merge, push, approve and deploy.
- The project's own rules stay in force: pushing must be allowed, deployments must be on, and an import must be finished. Every deployment started through MCP gets the security review, even in a project that skips it. (A run's own merge step deploys to dev by the project's setting, as always.)
- An environment an administrator turned off stays off: `deploy_dev` and `deploy_prod` are refused, and merging or promoting deploys nothing to it.
- `list_branches` marks branches that cannot be merged because they belong to an import or reconcile.
- Ticket text reaches Claude Code when it reads a ticket. People outside your team may have written it, so Copperforge tells Claude to treat it as data, but check what Claude proposes before you let it merge or deploy.
- Everything is logged under the administrator's name with "via MCP" and the token's name.
- Not possible through MCP: deploying past a blocked security review, settings, credentials, users, nodes, deleting things, backups and updates. Use the web pages.
