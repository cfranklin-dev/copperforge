# Chat, costs and monitoring

Keep an eye on runs, spending and who did what.

## Dashboard and runs

The **Dashboard** shows active and paused runs, failures and successes in the last 24 hours, tokens over 30 days, everything waiting for you, recent runs and activity. Refreshes every 10 seconds.

The **Runs** page lists every run, filterable by status.

## Approvals needed

**Monitor → Approvals needed** lists everything that waits for an administrator's decision, each with a link to the page where you make it:

- runs paused at an approval gate
- the latest deployment to prod or dev when its security review blocked it
- tickets that may go against the project context, and drafted changes to that context
- proposed container templates
- imports and reconciles waiting for your next step
- nodes that have enrolled and need approving

The Dashboard shows the first ten under *Waiting for you*, and the [Projects list](projects.md#the-projects-list) counts them per project.

## App health

About once a minute, Copperforge checks every deployed app that is meant to be running. An app with a health check URL is online when that answers with a 2xx status; without one, when any of its addresses answers without a server error. Each address is also checked on its own, so the Projects list shows only those that work.

An app counts as down after two failed checks in a row. Going down and coming back are logged in the project's activity. Nothing is checked while a deployment runs, or while the app is turned off or stopped because dev matches prod.

The checks come from Copperforge itself, so an address that only works from elsewhere shows as offline.

## Chat

Talk a project through with Claude. Choose a **model** (Claude Opus 5.5, Sonnet 5.5, Fable 5.2 or Haiku 5.5) and a **project**, or **None (new project)** to plan one from scratch. Replies stream live.

Each model uses Copperforge's built-in base prompt with, as its additional requirements, a short Copperforge persona plus a note describing Copperforge and the selected project: its description, context notes, and workflows with their steps.

With a project selected, the model has the [repository tools](agent-tools.md#repository-tools) (read and write), plus the [issue and pull request tools](agent-tools.md#issue-and-pull-request-tools) when the remote is on GitHub, Gitea or Forgejo: it reads the chat's own branch `agentflow/chat-<id>` once it exists, else the project's default branch, and every write or deletion is committed straight to that chat branch, one commit per change. The chat branch lives in Copperforge's copy of the repository and is never pushed automatically; tool calls show up in the reply as `> [tool] …` lines.

In every chat the model can also **set things up for you**: `list_agents` shows the agents, `create_project` creates a project (name, description, context, optionally repository URL and default branch) and attaches the conversation to it, and `create_workflow` creates a workflow in a project with its variables and steps (agent, commit, merge or close-ticket steps, prompts, conditions, approval gates, repository access). It is told to show you the plan and wait for your go-ahead before creating anything. Everything it creates goes through the same validation as the forms (template references, variable names, agents that exist) and is logged in the activity log as "created from chat #N"; the reply links the new pages. It never sets credentials or turns on pushing or webhooks: do that on the project and workflow pages. Agents, settings and everything else stay in the forms.

**Chatting with an agent**: agents with **Available in chat** ticked are listed under *Agents* in the model list. Picking one makes it reply with its own model, effort, output limit and system prompt (in place of the persona, inside the base prompt modules the agent chose), followed by the same Copperforge and project note, so it knows the selected project's context; it has the same tools as any chat. Replies are labelled with the agent's name. The agent's settings are read for every reply, so edits apply to the next message; if the toggle is turned off or the agent is deleted, pick something else to carry on.

You can change the model, agent or project between messages, and each message uses the current selection. The conversation is saved, so it is still there after a reload. The page opens on the most recent conversation; the **Conversations** list beside it shows the last 50 (titled by their first message, with the project) and opens any of them at `/chat/<id>`, where you can carry on. **New chat** starts over. **Enter** sends; **Shift+Enter** adds a new line.

Below the message box, a **token estimate** shows how many input tokens the next reply would use (system prompt, conversation so far, your draft and tool definitions) for the selected model or agent and project; it comes from the Anthropic token-counting endpoint, which is free and generates nothing, and refreshes as you type, switch model or project, and after each reply.

A reply that fails, for example on a refusal, a token limit or a restart, is shown with the reason and left out of the history sent with later turns.

Long conversations are compacted by the API: when the history grows past its threshold, the model summarises the earlier turns, Copperforge stores that summary with the reply, and later replies send the summary instead of the full history. Each reply shows its uncached input, cache reads and cache writes separately.

## Tickets

Requests submitted through the ticket portal, filterable by project, status, priority, type and age. Open one to change its status (open, in progress, resolved, closed), priority (low, normal, high, urgent) or type (bug, feature, question, task), reply to the submitter, or delete it. Each project's tickets are also on its **Tickets** tab (`/projects/<id>/tickets`), which also sets which ticket types [start a workflow automatically](tickets.md#automatic-workflows-for-ticket-types).

## Costs

A project's **Cost** tab (`/projects/<id>/cost`) estimates what the project's model calls cost in US dollars, computed by Copperforge from the token counts it stored (uncached input, cache reads, cache writes, output) and Anthropic list prices, the same figures the [spend caps](#spend-caps) and the navbar balance use; nothing is read from Anthropic's billing.

It shows the all-time total (runs plus the project's chat replies, the [ticket interpreter](tickets.md#automatic-workflows-for-ticket-types)'s questions, and the [commit summaries](branches.md#merging-branches) of the Branches tab), what runs cost in the current spend-cap period (today or this calendar month, UTC; this month when no cap is set; the same figure as the *Spend cap* card), the project's **Spend cap** card (see [spend caps](#spend-caps)), the 10 **most expensive tickets** (the total of the runs each portal ticket started) and the 10 **most expensive runs** of any trigger (manual, webhook, schedule, ticket).

A run's cost includes its sub-workflow runs and attempts discarded by **Retry**; copied steps of a rerun cost nothing. Usage of models without a known price is listed as not counted (tokens, calls and model names) rather than priced at zero.

Not counted at all: repository analyses and context refreshes, the deployment settings autofill and portal ticket description drafts (Copperforge does not store their tokens), and runs of deleted workflows or projects (and interpreter use of deleted tickets). Your bill can differ (discounts, price changes).

### Spend caps

Spend caps are optional limits in US dollars at Anthropic list price (the same prices as the navbar balance tracker; usage of models without a known price is not counted and the run page shows those tokens separately).

A **workflow** can cap each run (*Spend cap per run* on the workflow's edit form; each run keeps the cap it started with, and sub-workflow runs count against their parent's cap).

A **project** can cap what its runs cost per UTC day or calendar month (the *Spend cap* card on the project's **Cost** tab, which also shows this period's spend).

Before each agent step, Copperforge adds what the run (or project) has spent to the step's minimum cost (its first request's input, counted with the free token-counting API) and fails the run with **budget exceeded** instead of starting the step if that would pass a cap. A step with repository tools is also stopped between tool turns once its spend reaches a cap (partial output is kept). A single model request cannot be stopped half-way, so a run can end slightly above its cap. Steps that call no model (commit, merge, close ticket) are not checked.

The run page shows the cost so far against the run's cap and the project's. What a failed attempt cost still counts after **Retry** (and in the navbar balance), so retrying a run stopped by its own cap stops again at once: start a new run instead (a workflow cap is snapshotted), or raise the project cap to retry a run stopped by the project cap.

## Run notifications

On the **Settings** page, *Run notifications* sends a short message when a run **waits for approval**, **fails** or **succeeds** (choose which; approval waits and failures by default) to a **JSON webhook** (works with Slack and Discord incoming webhooks and Matrix bridges such as hookshot: the body has `text` and `content` plus `event`, `status`, `run_id`, `run_url`, `run_path`, `workflow`, `workflow_id`, `project`, `project_id` and `trigger`), an **ntfy** topic URL (optional access token; tapping the notification opens the run) or a **Gotify** server (application token required).

Messages never contain the run input, errors, step output or ticket text. The address and token are write-only: the form shows only that they are saved and the address's host; leave the fields blank to keep them. A saved token never follows a change of address or service: enter it again, or tick *Remove the saved token*.

Set the **link address** (the public URL of Copperforge) so messages link to the run; `AGENTFLOW_BASE_URL` takes precedence. **Send a test** sends an example message.

Each project's **Workflows** tab can override this: use the global settings, turn notifications off for the project, or send its runs to its own service. Sub-workflow runs are not notified (their parent is), and canceled or rejected runs are not notified. A failed delivery is logged in the activity log as `notify.failed`; it never affects the run.

## Activity log

The **Activity** page is the audit log of logins, configuration changes, run lifecycle, approvals and webhook changes, filterable by level. Every entry names who acted: the administrator user who made the request (by the name they had then), *Administrator* for the built-in administrator, a portal user for their own actions, or *automatic* for what Copperforge did by itself (the run engine, webhooks, schedules, notifications). Approvals, rejections, pushes, merges, deletions and settings changes are therefore attributable. **Acted by** filters the log by person, or to automatic entries only; the project **Logs** tab has the same column and filter.
