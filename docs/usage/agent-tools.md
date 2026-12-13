# Tools for agent steps

What an agent step can do besides writing text. Every tool is off until you give it to a step or allow it for a project.

## Repository tools

A step's **Repository access** decides what its agent can do with the project's git repository:

| Access | Tools |
|---|---|
| **None** (default) | No tools: text in, text out |
| **Read** | `list_files` (optional glob), `read_file` (a line range with `offset` and `limit`; long files in parts), `search_files` (regular expression, optional glob) |
| **Read & write** | The read tools plus `edit_file` (replace an exact snippet), `write_file` (complete new content, for new files) and `delete_file` |

The agent calls the tools as often as it needs within one step, up to its [request limit](#request-limit). Results are kept short: at most 300 paths per listing, 30,000 characters per read and 80 search matches, so agents narrow with globs, line ranges and subdirectories. Long tool loops get a task budget of 200,000 tokens so the model paces itself, and once a step's context passes 100,000 tokens old tool results are cleared in batches, on models that support it. Each call appears in the live output as a `> [tool] …` line, so you can see what it read and wrote; the lines stay in the saved output. Consecutive tool lines follow each other directly, and runs of blank lines are collapsed to one.

- **What it reads**: the run's base, which is the remote's default branch (or the local default branch without a remote), fetched once when the run first uses a tool and then pinned for the whole run, plus every change earlier steps of the run have written.
- **Writes are staged, not committed.** A write or deletion is recorded as a pending change of the run, visible to later steps. The run page lists the *uncommitted repository changes* with the full new content of each file. Only a [commit step](workflows.md#commit-steps) commits them; pending changes are never pushed. If a step is retried, or interrupted by a restart, its own uncommitted changes are kept, and the agent is told to check them and continue. To start without them, use [Rerun from here](runs.md) on the step instead.
- Paths are relative to the repository root. `..`, `.git` and Copperforge's own `.agentflow/` directory are refused; files are limited to 1 MiB of UTF-8 text, and a run can have at most 200 changed files.
- If the repository cannot be opened (for example a remote that has never been fetched), the step fails with the reason before calling the model.

## Request limit

A step can make a limited number of model requests: 60, or 120 for a new project's initial build and for steps whose [dev node tools](#dev-node-tools) are available. A chat reply can make 60. One request can hold many tool calls, and agents are told to send independent calls together.

When 10 requests are left, and again at 3, the agent is told to finish and to mark its reply if required work is missing. The step fails when the agent marks its work as unfinished or runs out of requests, so later steps do not commit or merge it. **Retry** runs it again and keeps its uncommitted changes, so it continues where it stopped. If it keeps running out, give it a smaller task or split the work over several steps.

## Issue and pull request tools

When the project's repository URL points at **GitHub, Gitea or Forgejo**, a step with repository access (read or read & write) and the chat about the project also get read-only tools for the repository's issues and pull requests:

| Tool | Returns |
|---|---|
| `list_issues` | Issues (not pull requests), open, closed or all, 20 per page: number, state, title, author, labels, comment count, last update |
| `read_issue` | One issue's description and its first 20 comments |
| `list_pull_requests` | Pull requests, 20 per page: number, state (open, draft, merged, closed), title, branches, author |
| `read_pull_request` | Description, branches, changed files (up to 100) and the first 20 comments; with `include_diff`, the unified diff in parts (30,000 characters each) |

The forge is worked out from the repository URL: `github.com` uses the GitHub API; any other host is treated as Gitea or Forgejo, with the API at `/api/v1` on the same host (for SSH URLs, `https://` on the default port). GitLab is not supported. The requests use the project's **access token**; without one only a public repository's issues are visible. The model only picks numbers, states and pages, never a URL, so the token is only ever sent to the project's own forge, and it never appears in prompts or tool results. The tools cannot comment, close, merge or open anything. The project page says which API the tools use. Issue text is written by other people, so agents are told to treat it as data, not instructions.

## Dev node tools

An agent step with repository access can get **dev node tools** (tick *Dev node tools* in the step form, shown as a *dev node* badge). When the project has a dev node and deployments are on (instance and project), the agent gets:

- `dev_node_check`: one read-only diagnostic on the dev node, run as the unprivileged `coppersmith` user, the same fixed checks the deployment troubleshooter uses: the app's container logs, containers, the release marker, files in the app directory, listening ports, an HTTP request from the node itself to a local port, system state and service logs. Output is capped and the project's deployment secrets are removed. At most 40 per step.
- `deploy_dev`: redeploys the tip of the default branch to the dev node and waits for the result (up to 15 minutes), returning the status, the security review's verdict and the end of the deployment log. Only merged code is deployed, so a fix an agent writes reaches the dev node after a commit step and a merge step. These deployments (trigger `dev-agent`) are always reviewed by Claude Fable first, like merges by unattended runs, even in a project set to deploy without a review. At most 3 per step.

- `test_container_run` (only in projects that allow it): runs a shell command in this step's **test container** on the dev node. See [Test containers](#test-containers).

Without a dev node, or with deployments off, the step runs without the tools and its prompt says why. A workflow that troubleshoots dev could be: *Investigate* (read, dev node tools) → *Fix* (write) → Commit → Merge → *Verify* (read, dev node tools, which redeploys and checks).

The tools are opt-in per step. The only built-in steps with them are the Code steps of *Quick bug fix* and *Quick feature*, so ticket-triggered runs can check the dev node and, in projects that allow [test containers](#test-containers), run commands there. Output from the node comes from the deployed app (which may log user data), so give them to steps of workflows you trust with it; the step's text is shown on the run page and saved in the run records on the run branch, so anything the agent quotes can reach the remote when that branch is pushed.

## Downloads from the internet

The Coder and the app builder can download files such as images, fonts or vendored libraries into the repository. This is **off by default**: tick *Let the Coder and the app builder download files from the internet* on the project's edit page, or in the new-project wizard so that the first build has it too.

- `download_file` takes an https URL and a repository path. The file, text or binary, is staged like the agent's other changes and shows on the run page; binary files show only their size.
- Limits: 10 MB per file, 30 downloads and 40 MB per step, https on port 443 only. Private, LAN and other non-public addresses are refused, also when a public URL redirects to one.
- Every attempt, failed ones included, is logged on the run and in Activity with its full URL. Check these when an agent works on untrusted input such as tickets: a misled agent could put project data in a URL.
- Other agents, read-only steps, the docs writer, the merge resolver, the importer and the chat never get the tool. A proxy configured for the container is not used for downloads.

## Ticket images

In a run started by a ticket with images, every agent step can look at them with `view_ticket_image`. Steps of the Coder with read & write access can also add one to the repository with `save_ticket_image`, for example a logo the ticket asks to use.

- The image is staged unchanged, like the agent's other changes, and shows on the run page with its size. Each save is logged on the run.
- The file name must end in the image's own type (`.png`, `.jpg` or `.jpeg`, `.gif`, `.webp`). At most 20 saves per step.
- The Coder is told to save an image only when the ticket asks for it to be part of the app, never screenshots of a problem. The built-in quick workflows commit and merge without an approval, so a saved image can reach the deployed app. If you want to check first, map the ticket type to an edited clone with an approval gate.

## Test containers

Test containers let an agent build and test its changes. They are **off by default**: tick *Let agent steps with dev node tools run commands in test containers on the dev node* under the project's **Deployment settings** (Deploy tab). With it on, every agent step with dev node tools in that project gets `test_container_run`, ticket-triggered workflows included. The agent's commands are free-form and **not reviewed**, so turn it on only for projects whose workflows you trust with that.

- **One container per step**, in the `coppersmith` user's rootless Docker on the dev node, created by the step's first command and removed (with its network, firewall rules and files) when the step ends. A container left behind stops after 4 hours, and later commands sweep old test files and networks.
- **Image**: the agent picks one of the images in the project's container template (Docker tab): a service's published image, or a base image (`FROM` line) of a built service's Dockerfile on the default branch. A distroless or `scratch` image cannot run commands, so choose the build stage's image.
- **Files**: before each command, the repository as the step sees it (its base commit plus the run's pending changes, without `.agentflow/`) is copied into `/workspace`, the working directory, and files the run deleted are removed there. Files the commands create (dependencies, build output) stay for the step's later commands. Nothing the container changes reaches the repository: the agent writes files with the repository tools.
- **Isolation**: no bind mounts, volumes, `.env`, published ports, managed database or app networks; 2 GB of memory and 1024 processes at most (where the node's cgroups allow limits); `NET_RAW` and `MKNOD` dropped, `no-new-privileges`. The container has a network of its own. It can reach the internet (to download dependencies), but rules in rootless Docker's network namespace reject traffic to private, loopback, link-local, carrier-grade NAT, multicast and reserved IPv4 addresses (the LAN, the node, its other containers, cloud metadata). If those rules cannot be set, no container starts. Public addresses, including the node's own public address, stay reachable.
- **Limits**: 60 commands per step, 10 minutes per command by default (at most 30), the last 16,000 characters of output returned, deployment secrets removed from it. A command that runs out of time is killed inside the container.
- App directories starting with `cftest.` are reserved for test containers.
