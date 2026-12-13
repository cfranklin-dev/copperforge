# Runs

Start a workflow, follow it live, approve its gates and retry what failed.

## Start and follow a run

![A run waiting for approval, with its uncommitted changes](../images/run-approval.png)

On the workflow page, enter an **input** (a feature request, a bug report, a pasted issue), adjust the workflow's variables if it has any, and click **Run workflow**.

### Estimate tokens

**Estimate tokens**, next to *Run workflow*, asks the Anthropic token-counting endpoint (free, nothing is generated) how many input tokens each agent step's first request would use with that input and those variables: the system prompt, project context, tool definitions and rendered prompt. Earlier steps' outputs are not known before the run, so they count as empty, and steps with repository tools also read tool results on later turns; the table notes both, lists each agent's max output tokens, and totals them. It needs an API key.

The run page then:

- streams each step's output live
- shows the rendered prompt, stop reason, duration and token usage per step
- totals tokens for the run, with uncached input, prompt-cache reads and cache writes shown apart, so you can see whether caching works: every request uses automatic prompt caching, and the static base prompt is cached separately and shared by every agent with the same modules
- has **Copy** buttons on finished outputs
- shows a **design preview** under any succeeded step whose output contains a complete HTML document (a fenced `html` block starting with `<!DOCTYPE html>` or `<html>`, as a design agent you create can write): the prototype renders in a sandboxed frame, **Open in new tab** shows it full size, and the raw output moves into a collapsible *Output* section. The prototype runs its inline styles and scripts but cannot load anything, reach Copperforge or your session, submit forms or open windows. **Design server**: when a design needs several pages or shared assets, a step can write each file as its own fenced block named in the info string (```` ```html file=index.html ````, ```` ```css file=styles.css ````, ```` ```html file=settings.html ````), and Copperforge serves them as a small website at `/design/<token>/`, opening on `index.html`; pages link to each other and load their stylesheets and scripts with relative URLs. The frame shows that site, and *Design server link* under it lists the link and the files. Single-document prototypes get a design server link too. The link needs no login, because the sandboxed page cannot send your session cookie: its token is an unguessable HMAC of the run and step, so anyone with the link can open that design (read-only, sandboxed, nothing else), so share it with care. Only `.html`, `.css`, `.js`, `.svg`, `.json` and `.txt` files are served, and the pages may load only the site's own files. Nothing runs as a separate process: Copperforge serves the files from the step's stored output.

### Run controls

| Control | When | Effect |
|---|---|---|
| **Approve & continue** | Run is *awaiting approval* | Runs the gated step |
| **Reject** | Run is *awaiting approval* | Stops the run, with an optional reason |
| **Cancel run** | Queued, running or paused | Aborts the current API request; remaining steps are canceled |
| **Retry** | Failed or canceled | Re-runs from the first step that did not succeed; earlier outputs and approvals are kept, and so are that step's uncommitted repository changes |
| **Rerun from here** | A step of a finished top-level run whose earlier steps all succeeded or were skipped by their condition, and include no commit, merge or close-ticket step that ran | Opens a form to edit this step's rendered prompt (or render its template again) and the run's variables, then starts a **new run** from this step |
| **Save to repository / Save again** | Finished, not saved or saving failed | Commits the run to its branch again (never pushes) |
| **Push to remote…** | Finished and saved, not pushed, project allows pushing | After you confirm, pushes the run's branch to the remote |

Editing a workflow or agent never changes runs that already exist: each run keeps a snapshot of its configuration.

### Rerun from here

**Rerun from here** makes prompt iteration cheap: to try a different prompt for step 4 of 6, open step 4's *Rerun from here*, edit the prompt it was sent (or choose to render the template again, for example after changing a variable) and start the rerun. The new run (a new run ID and branch, marked *rerun* in run lists, with the source run's trigger so conditions such as `eq .Run.Trigger "ticket"` decide as they did) copies steps 1 to 3 from the source run, marked *copied*, without calling the model, so they cost nothing again and their tokens are not counted in the new run's totals or spend caps; later steps receive their results through `{{step "Name"}}` as usual. It uses the source run's snapshot (steps, agent settings, input, ticket and repository base), not the workflow's current configuration. Files the copied steps staged become pending changes of the new run, so its later steps see the same files and a later commit step commits them to the new run's branch. A commit, merge or close-ticket step that ran cannot be copied (the new run would claim a commit, merge or closed ticket it never made), so *Rerun from here* is offered only up to the first such step; use **Retry** for later failures. Approval gates from the chosen step on ask again. Only agent steps take an edited prompt; for commit, merge, close-ticket and workflows steps you can change the variables. The new run's page links back to its source.

### One run per project at a time

A project works on one request at a time: while one of its runs is running or waiting for approval, every other run of that project (from any of its workflows, started by hand or by a webhook) stays *queued*, and its page says which run it is waiting for. Runs of other projects are not held up. When the run finishes, is rejected or is canceled, the oldest waiting run starts; a run that was just approved continues before any other run of its project.
