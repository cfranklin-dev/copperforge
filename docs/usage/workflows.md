# Workflows

A workflow is an ordered list of steps with variables. This page covers building one; [Runs](runs.md) covers starting it.

## Create a workflow

**Workflows → New workflow**: choose the project, a name and a starting template:

- **Code → Summarize → Commit**: the Coder (repository access *write*) makes the change, the Summarizer writes a Conventional Commits message, and a commit step saves it to the run branch for you to review and merge.
- **Blank**

### Built-in quick workflows

**Quick bug fix** and **Quick feature** are built-in workflows shared by every project: Code (Coder, repository access *write*, [dev node tools](agent-tools.md#dev-node-tools)) → Summarize (Summarizer) → Commit → Merge → Close ticket, with no approval gate. The Summarize step writes a Conventional Commits subject plus a few bullet points; that one summary is the commit message, the merge message and the note the ticket's submitter receives. Every project, existing ones included, has both, and bug and feature tickets start them (see [Automatic workflows](tickets.md#automatic-workflows-for-ticket-types)). They are defined in Copperforge and kept up to date at every start, so their steps, variables, name and description cannot be edited and they cannot be deleted; only each project's spend cap per run can be set. **Disable** on the workflow page turns one off for that project: nothing starts it (manual runs, reruns, tickets, webhooks, schedules) until you **Enable** it again, and it stays disabled across restarts. **Clone** makes an editable copy. The top-level **Workflows** page lists them with a *built-in* badge; untick **Show built-in workflows** there to hide them (ticked on every visit).

### Clone

**Clone**, on the workflows lists and the workflow page, copies a workflow into the same project as "*Name* (copy)", with its steps (same agents, prompts, conditions, approval gates and repository access) and variables. The copy starts with its webhook off and a new webhook token; run history, ticket triggers and Forgejo hooks stay with the original.

### Export and import

Export and import move workflows between instances or into git. **Export** on a workflow page downloads it as `<name>.copperforge.json`, together with any sub-workflows its workflows steps run; **Export all** on a project's **Workflows** tab downloads every workflow of the project. The JSON file (format `copperforge-workflows`, version 1) holds each workflow's name, description, spend cap, variables (defaults, descriptions, choices) and steps (type, agent name, prompt template, condition, approval flag, repository access, batch flag, sub-workflows by name, dev node tools flag), plus the agents the steps use (model, effort, max output tokens, system prompt, base prompt modules, whether the base prompt is skipped). Webhook tokens and settings, schedules, notification targets, project settings and credentials, and run history are never included. **Import workflows** on the Workflows tab takes such a file (upload, or paste its contents; 1 MiB max) and checks everything before saving anything: step names, types, agents, templates and conditions (which may only use earlier steps and declared variables), repository access, sub-workflows (from the file or already in the project, without approval gates or workflows steps of their own), variables, and the agents' models, effort and modules, the same checks as the editors. Agents are matched to existing agents by name, case-insensitively, and are not changed; agents the instance lacks are created from the file (not offered in chat). A workflow whose name the project already has is imported as "*Name* (imported)". Imported workflows start with their webhook off and a new token, and with no schedule. Any problem imports nothing and says which workflow, step or agent failed.

### Steps

On the workflow page, steps can be added, edited inline, moved up and down, or removed. Each step has:

- **Type**: *Agent* (a model call), *Commit* (see [Commit steps](#commit-steps)), *Merge* (see [Merge steps](#merge-steps)), *Close ticket* (see [Close-ticket steps](#close-ticket-steps)), *Workflows* (see [Workflows steps](#workflows-steps)).
- **Agent** (agent steps)
- **Prompt template**: Go `text/template` syntax. The buttons above the editor insert variables at the cursor. For a commit or merge step it is the commit message, and for a close-ticket step the closing note; both may be left empty.
- **Run only if** (optional): a condition; when it is false the step is skipped (see [Conditional steps](#conditional-steps)).
- **Repository access**: which repository tools the agent gets (see [Repository tools](agent-tools.md#repository-tools)).
- **Dev node tools** (agent steps with repository access): read-only checks on the project's dev node and a security-reviewed redeploy of the dev branch there (see [Dev node tools](agent-tools.md#dev-node-tools)).
- **Not urgent** (agent steps without repository access): the step goes through the Message Batches API at half the price. A batch usually finishes within minutes but can take up to 24 hours; the run waits, the output appears all at once, and a restart resumes waiting for the same batch instead of paying again. Canceling the run cancels the batch.
- **Require human approval**: the run pauses before this step.

The templates leave the project context out of their prompts: Copperforge adds it to every step's system prompt, where it is cached. The project context is limited to 60,000 characters (about 15,000 tokens), because it is sent with every model call; an older, longer context keeps working but must be shortened before the project form saves again.

Later steps receive a step's **final reply** through `{{step "Name"}}` and `{{.Previous}}`: for a step that used tools, the text of its last turn without the `> [tool]` activity lines, followed by the list of files it staged (later steps with repository access can read them). The run page still shows everything the step produced. Before each action an agent writes a one-sentence `[action] …` line (asked for by the base prompt); Copperforge stores these as the step's live status and leaves them out of what later steps receive. On the run page each running step shows its latest activity on one line, updated live (the latest `[action]` or tool summary, *Thinking…* while the model thinks, *Preparing <tool>…* while it writes the input of a tool call it has not announced, or *Writing reply…* while it writes), and its full live output behind **Live output**, which keeps receiving text while closed. Opening it shows the end of the output and follows new lines as they arrive; scroll up to read earlier text without being pulled down, and scroll back to the end to follow again; finished steps keep their last activity line above their output.

## Commit steps

A **commit step** calls no model: it commits the run's pending repository changes to the run's branch `agentflow/run-<id>`, on top of the base the run's tools read from, and marks them committed. The run page then lists them under *Committed repository changes* with the commit. Its prompt template is the commit message (Go template with the same data as prompts; empty means `<workflow>: <step>`); Copperforge adds a line naming the run and an `AgentFlow-Run: <id>` trailer. With no pending changes it succeeds and says there was nothing to commit.

Tick **Require human approval** on a commit step to review the changes first: the run pauses before the commit and the run page shows a **unified diff** of every pending file against what the commit would build on (the run's branch once an earlier commit step created it, else the commit the run started from), collapsible per file with its added and removed line counts; new and deleted files are marked, binary files and files over 512 KB show a note instead, and long diffs are cut at 4,000 lines. **Drop this change** on a file leaves it out: the commit step then commits only the remaining changes, later steps read that file as it was, and the run page lists it as dropped (a later step that writes the file again makes it pending again). **Approve & continue** commits what remains while **Reject** ends the run with nothing committed. Diffs and drop buttons appear at any approval gate while the run has pending changes; dropping is refused once the run moves on. A typical workflow is *Implement* (read & write) → *Review* (read) → *Commit* (approval).

A workflow can have several commit steps; each one commits what is pending at that point. Changes still pending when a run ends are not committed. The end-of-run save of the run's output (`.agentflow/runs/<id>/`) goes on top of the committed changes on the same branch. A commit step never pushes.

## Merge steps

A **merge step** calls no model: it merges the run's branch `agentflow/run-<id>` into the project's default branch inside Copperforge, exactly like **Merge** on the [Branches tab](branches.md#merging-branches). Put it after a commit step: a run whose branch has no commits yet succeeds with "nothing to merge", and a branch that is already merged succeeds too. A conflict fails the step and the run, with the conflicting files in the error. Its prompt template is the merge commit message (empty means `Merge branch 'agentflow/run-<id>' into <default branch>`; Copperforge adds a line naming the run and an `AgentFlow-Run: <id>` trailer). It is only used when a merge commit is needed, not for a fast-forward. A merge step never pushes: for a project with a remote, push the default branch from the Branches tab. Tick **Require human approval** to review the branch before it is merged. A typical workflow is *Implement* (read & write) → *Review* (read) → *Commit* → *Merge* (approval).

The end-of-run save adds the run's records to its branch after the merge step, so the branch shows up on the Branches tab again, with only run records; merge it again if you want those in the default branch too.

## Close-ticket steps

A **close-ticket step** calls no model: it closes the [ticket](tickets.md#automatic-workflows-for-ticket-types) that started the run, adding its note as a comment from *Copperforge*, which the submitter sees on the portal. Its prompt template is the note, rendered like any other template, so it can quote earlier steps (`{{step "Summary"}}`). When the run has merged its branch with a [merge step](#merge-steps), the note references the merge by its commit ID: use `{{.Run.MergeCommit}}` to place it yourself, otherwise Copperforge appends "Merged into &lt;default branch&gt; as commit &lt;id&gt;." An empty note becomes "This ticket has been resolved." The submitter sees only the note: it does not name the run, its branch or the workflow, and the project's **Logs** tab records which run closed the ticket. Write the template with that reader in mind, since anything it quotes from earlier steps (model output) goes to the submitter. If the ticket is mirrored to Forgejo, the comment is copied to the issue and the issue is closed.

### The submitter confirms the fix

The step marks the ticket *resolved* rather than closed, and the portal asks the submitter **Is this fixed?** *Yes, it is fixed* closes the ticket; *No, it still needs work* needs a comment saying what is still wrong, reopens the ticket (status *open*; the project's **Logs** tab records `ticket.reopened`) and, when the ticket's type has an automatic workflow, [starts that workflow again](tickets.md#when-the-submitter-says-it-still-needs-work) with the comment. A resolved ticket nobody answers closes by itself after 7 days, with a comment saying so (checked hourly). Setting a ticket to *resolved* on its page asks the same question; you can still set *closed* yourself at any time. A ticket without a submitter (created by an administrator, or whose user was deleted) is closed straight away, since nobody can confirm it.

The ticket is the one that started the run (trigger `ticket`). A manual run can name one instead in a `ticket_id` [variable](#workflow-variables), which must hold a ticket number of the same project; webhook runs never pick a ticket this way, because webhook callers can set variables. A run with no ticket fails at the step, so guard the step with `eq .Run.Trigger "ticket"` if the workflow also runs by hand or by webhook. A ticket that is already closed gets the note as a comment and stays closed. Tick **Require human approval** to read the note's inputs before the submitter does. A typical ticket workflow is *Implement* (read & write) → *Review* → *Commit* → *Merge* (approval) → *Close ticket*.

## Workflows steps

A **workflows step** calls no model of its own: it runs the workflows you choose (other workflows of the same project) **in parallel**, each as a sub-workflow run, waits for all of them and passes their results on. Its output has one section per sub-workflow (`## <workflow> (run #<id>)` followed by that run's final result: its last succeeded step's reply), so a later step can combine them with `{{step "Name"}}`. Its prompt template is the input of every sub-workflow run (empty means the run's own input); sub-workflow runs use their workflows' default variables.

Sub-workflow runs appear in the run list and on the step, link back to their parent, and run inside the parent's step, so the one-run-per-project rule does not hold them back and they never wait for a free worker. They cannot have approval gates or workflows steps of their own (no nesting, no loops); the form lists such workflows as unavailable, and the step fails if one gains them later. If a sub-workflow fails, the step fails with its reason; **Retry** on the parent reruns only the sub-workflows that did not succeed, and a restart does the same. Cancel the parent to cancel all of them; a sub-workflow run cannot be retried on its own.

## Template variables

| Expression | Value |
|---|---|
| `{{.Input}}` | The run input |
| `{{.Vars.name}}` or `{{var "name"}}` | A [workflow variable](#workflow-variables) |
| `{{.Previous}}` | Output of the most recent step that ran |
| `{{step "Plan"}}` | Output of an earlier step, by name (empty if that step was skipped) |
| `{{.Project.Name}}`, `.Context`, `.RepoURL`, `.DefaultBranch`, `.Description` | Project fields |
| `{{.Workflow.Name}}`, `{{.Run.ID}}`, `{{.Run.Trigger}}` | Run metadata |
| `{{.Run.TicketID}}` | The ticket that started the run (`0` if none) |
| `{{.Run.MergeCommit}}` | Commit ID made by the run's last merge step (empty before one has run) |
| `trim`, `upper`, `lower`, `contains`, `hasPrefix`, `hasSuffix` | Helper functions, e.g. `{{trim .Input}}` |

Conditionals work as usual: `{{with .Project.Context}}Context:\n{{.}}{{end}}` or `{{if eq .Vars.mode "full"}}Also update the docs.{{end}}`.

Templates are validated on save. Unknown fields, unknown variables, syntax errors and references to steps that do not run *earlier* are rejected. If reordering steps or removing a variable breaks a reference, the step is flagged and the **Run workflow** button stays disabled until it is fixed. A webhook-triggered run would fail at that step.

## Workflow variables

The **Variables** section of the workflow page declares inputs that each run fills in. A variable has:

- a **name** (letters, digits and `_`, starting with a letter or `_`), used as `{{.Vars.name}}`
- a **default value**
- optional **choices** (comma-separated). The run form then shows a drop-down, and any other value is rejected. Without choices the value is free text.
- a **description**, shown next to the field on the run form

When a run starts, its values are the defaults overridden by what was entered on the run form or sent by the webhook (see [webhooks](triggers.md#webhooks)). The values are saved with the run, shown on the run page and listed in the run's `README.md` in git. Editing a variable later does not change existing runs, and a **Retry** uses the run's original values.

## Conditional steps

A step's **Run only if** field holds one template expression, written without `{{ }}`. The step runs when it is true: `true`, a non-empty string or a non-zero number. Otherwise the step is marked *skipped* with the reason, and the run continues. A skipped step never asks for approval.

| Condition | Runs the step when |
|---|---|
| `eq .Vars.mode "full"` | the variable `mode` is `full` |
| `ne .Vars.target "docs"` | `target` is anything but `docs` |
| `.Vars.ticket` | `ticket` is not empty |
| `and (eq .Vars.mode "full") (ne .Vars.target "docs")` | both hold |
| `or (eq .Vars.env "staging") (eq .Vars.env "prod")` | either holds |
| `contains (step "Review") "CHANGES REQUESTED"` | an earlier step's output contains the text |
| `eq .Run.Trigger "webhook"` | the run was started by a webhook |

Note that a variable holding `false` or `no` is a non-empty string, so it counts as true; compare it explicitly, as in `eq .Vars.deploy "yes"`. Conditions are validated like templates, and a condition that fails at run time (for example after a variable was removed) fails the step.
