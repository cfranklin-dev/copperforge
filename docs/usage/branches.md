# Git, branches and project docs

Where run output goes, how branches are merged and pushed, and how Copperforge documents your project.

## Saved run output

Every project has its own git repository inside Copperforge. When a run ends, its outputs are committed to a branch named `agentflow/run-<id>`, with one Markdown file per step and a `README.md` summary under `.agentflow/runs/<id>/`. The run page shows the branch and commit; the project page shows the repository.

| Repository URL | What happens |
|---|---|
| none | Copperforge creates a **local repository** whose default branch holds a README commit. Run branches start from it. |
| set, pushing off | Copperforge fetches the remote's default branch and starts each run branch from its own copy of the default branch, so merges that are not pushed yet are included. When the remote's default branch is newer (or the local one is missing or shares no history with it), the run starts from the remote's instead. Branches stay inside Copperforge. |
| set, pushing allowed | As above. Branches still stay inside Copperforge until you push one: a finished, saved run shows **Push to remote…**, which asks for confirmation (naming the branch, commit and remote) before anything leaves Copperforge. The pushed branch is then ready to review or merge like any other branch; it also carries any merges into the default branch that are not pushed yet. |

### Pushing needs a person, unless you turn on automatic sync

The end-of-run save, **Save again**, commit steps, merges (including merge steps) and chat writes only commit inside Copperforge's copy of the repository. The only things that push are the confirmed **Push to remote…** button on a run page, the confirmed **Push &lt;branch&gt; to remote…** button on the Branches tab, and, for the prod branch when pushing is allowed, a confirmed **Promote** or upload to prod, and the server refuses push requests that do not carry that confirmation. Each push is recorded in the activity log. Pushes are never forced. After a push, saving again without changes keeps the run marked *pushed*; a new commit (for example after a retry) needs a new push.

### Automatic sync

Automatic sync is an opt-in card on the **Git configuration** tab. It needs a remote and pushing allowed. When it is on:

- Copperforge pushes the default (dev) branch after every merge, revert or merge step. Prod is pushed when you promote or upload files to it. Run branches are still pushed only by hand.
- Commits pushed to dev or prod from elsewhere are pulled when the remote calls the card's **push webhook**. Use **Register on owner/repo** for the configured Forgejo instance; on any other forge, add a push webhook with the URL and secret shown.
- Pulled dev commits get the same follow-ups as a merge: the context refresh, a docs run (where [turned on](#project-documentation)) and a dev deployment. Pulled prod commits are deployed to the prod node. **Neither is security-reviewed**, so only turn sync on when you trust everyone who can push to the repository.
- If both sides have new commits, Copperforge writes a merge commit and pushes it back. A conflict, or history rewritten on the remote, stops the sync with a warning on the **Logs** tab; nothing is forced or reset.
- Copperforge's own pushes do not start workflow webhook runs.

## Merging branches

![The Branches tab: dev and prod, unmerged branches and recent commits](../images/branches.png)

The project's **Branches** tab lists the run and chat branches (`agentflow/…`) that the default branch does not contain yet: the run with its status, the last commit, how many commits the branch adds, and how many files it changes outside `.agentflow/`. Branches that only add Copperforge's run records (most runs whose agents did not write files) are hidden behind **Show … branch(es) that only hold run records**.

**Merge** (after a confirmation) merges a branch into Copperforge's copy of the default branch: a fast-forward when the default branch has not moved, otherwise a merge commit. Copperforge merges whole files, not lines: a file changed on one side only takes that side's version, and a file changed differently on both sides is a **conflict**. A conflicting merge is refused, lists the files and changes nothing; resolve it in a new run (or outside Copperforge) and merge again. The branch of a run that is still active cannot be merged until the run ends.

- **No remote**: the default branch is where run branches start, so the next run builds on the merged work.
- **With a remote**: new runs keep starting from the remote's default branch, so merged work reaches them only after it is pushed. The tab shows how many merged commits the remote lacks. With pushing allowed, **Push &lt;branch&gt; to remote…** pushes the default branch after a confirmation; it is never forced. If the remote's default branch has new commits, they are merged in first (a conflict stops the push). Each merge and push is logged on the project's **Logs** tab.

A workflow can merge its own branch with a [merge step](workflows.md#merge-steps).

### Resolving a merge conflict

The branch of an [import or reconcile](importing.md) run has neither button: its wizard merges the accepted one. A branch left over from an earlier or discarded attempt is marked *superseded*, because merging it would put its older files back.

When a merge is refused because both sides changed the same files, **Resolve…** (next to **Merge** on the **Branches** tab, or **Show the conflict and resolve…** on a run whose merge step failed) hands the conflict to Copperforge's built-in merge resolver:

- Opening a run whose merge step hit a conflict shows a popup with the reason, what the default branch did since the branch started, and each side's diff of every conflicting file.
- **Resolve** prepares a merge of the branch into Copperforge's copy of the default branch, with the branch's other changes applied and each conflicting file merged line by line: parts only one side changed are merged, and only the parts both sides changed are left between git-style conflict markers (`<<<<<<<`, `|||||||`, `=======`, `>>>>>>>`; a file deleted on one side keeps both whole versions). If no markers remain, because the two sides changed different lines, that merge is merged straight away (as a fast-forward, logged as `git.resolved`) and no run is needed; review the files afterwards. Otherwise it starts a run of the project's **Resolve merge conflict** workflow (an internal workflow, created the first time) from that merge, with trigger `resolve`: the built-in merge resolver (Claude Opus 5.5, repository access *write*) combines both sides and removes the markers, a **Commit** step with an approval gate shows you the diff, and a **Merge** step merges the result, which is a fast-forward. The original branch then counts as merged.
- Nothing is pushed. Any merge (button or merge step) is refused while a file it would bring in still contains conflict markers, so a half-finished resolution cannot land. Binary files cannot be resolved this way.

## Project documentation

Every project can keep its own documentation in its repository, written by Copperforge's built-in docs writer and shown on the **Docs** tab:

- The files are fixed: `docs/copperforge/api.md` (every HTTP/API endpoint: method, path, auth, parameters, responses, errors), `docs/copperforge/admin.md` (installation, configuration, deployment, backups, troubleshooting) and `docs/copperforge/user.md` (the end-user guide).
- **Regenerate docs** on the Docs tab starts the project's internal **Update docs** workflow: the built-in docs writer (Claude Sonnet 5.5, effort medium, repository access *write*; not an agent) reads the code and updates the three files (rewriting them only when missing), then **Commit** and **Publish** steps put them on Copperforge's copy of the default branch. There is nothing to approve or merge. Because nobody reviews the change first, a docs run can write only inside `docs/copperforge/`. It is pushed only with [automatic sync](#automatic-sync) on; otherwise use **Push** on the Branches tab.
- **Automatic updates are off by default.** **Update after every merge** on the Docs tab turns them on: then every merge into the default branch (a merge step, **Merge** or a line-by-line **Resolve** on the Branches tab, a **Revert**, an upload to dev) queues a docs run (trigger `docs`). Its repository tools start from Copperforge's copy of the default branch at that moment, so unpushed merges are documented too. Publishing the documentation starts no docs run, context refresh or dev deployment. While a docs run is still waiting to start, further merges and **Regenerate docs** reuse it (moved to the newest commit) instead of queueing more.
- Docs runs are normal workflow runs: they wait for the project's other runs, count on the **Cost** tab and are stopped by spend caps. Without an API key no docs run is queued after a merge (logged on the Logs tab). With automatic updates on, changes pushed to the remote outside Copperforge start one only with [automatic sync](#automatic-sync) on; otherwise add a webhook to the *Update docs* workflow if you want that.
- **Stop updating after merges** on the Docs tab turns automatic updates off again.

### Reverting a commit

**Recent commits on &lt;branch&gt;** lists the last 15 commits of the default branch (following first parents), each with a **Revert** button. After a confirmation it adds a new commit to Copperforge's copy of the default branch that undoes that commit's changes, like `git revert`; history is never rewritten and nothing is pushed (push it from the same tab as for merges). Reverting a merge commit undoes everything that merge brought in. If a file the commit changed has been changed again since, the revert is refused and changes nothing. A successful revert recalculates the project context and queues a docs run like a merge, and is logged (`git.reverted`).

### Files of dev and prod

**Files and upload** next to each branch in the *Dev and prod* card opens that branch's current files (`/projects/<id>/branches/dev/files` and `.../prod/files`), read from Copperforge's copy of the repository. Text files up to 512 KB are shown, and every file can be downloaded. The form below the list uploads files straight to that branch, after a confirmation:

- The files of one upload (at most 25 MB together, any type) become one commit in the folder you name. Files with the same name are replaced, and a new folder is created. Nothing can be written to `.git` or `.agentflow/`. Don't upload secrets: they stay in the history.
- **Upload to dev** counts as a change of the dev branch like a merge: it starts the context refresh, the docs run (where turned on) and the dev deployment. It is pushed only with automatic sync on; otherwise use **Push**.
- **Upload to prod** works like a promotion: prod is pushed to the remote when pushing is allowed, and the new commit is security-reviewed and deployed to production when deployments are on. It needs a prod branch, so promote once first. The files are not added to dev. If dev later changes the same files differently, **Promote** stops on a conflict until you resolve it.
- Uploads are refused while the project is still being [imported](importing.md#import-an-existing-repository).

### Viewing a commit

Every commit ID on the Branches tab (the tip the default branch is at, each unmerged branch's last commit, and the recent commits) is a link. Clicking it opens a popup with that commit's diff against its first parent (its **Close** button stays at the top while you scroll): the first commit of a repository is compared with an empty tree, and a merge commit shows everything it brought into the branch it was merged into. Binary files and files over 512 KB are listed without a diff, and very large commits are cut (200 files, 6,000 diff lines; the rest are listed or counted). Copperforge's run records under `.agentflow/` are collapsed. Without JavaScript the link opens the same view as a page. Viewing a commit reads Copperforge's copy of the repository only; it never fetches and calls no model.
- **Summarize with Claude Haiku** asks Claude Haiku 5.5 for a short summary (one sentence plus a few bullet points) of the commit. It runs only when you click it. The model sees the commit message, the diff (cut at about 60,000 characters) and the project context, has no tools, and is told to treat the repository content as data. Run records under `.agentflow/` are never sent (they can contain run input such as ticket text), only counted; a commit that changes nothing else (the tip of a run branch usually is one) offers no summary, and its parent commit is a link in the popup.
- The summary is saved per project and commit, so reopening the commit shows it again at no cost. A failed attempt (no API key, an API error, a refusal or a cut-off reply) shows the reason and saves nothing but its token use, so you can try again.
- Summaries' token use (failed attempts included) counts on the **Cost** tab and in the navbar balance, but not toward the spend cap, like chat. Each summary is logged on the Logs tab (`commit.summarized`).

## Credentials for a remote

- **HTTPS** (`https://…`): public repositories can be fetched without credentials. To push, or to read a private repository, create an access token with permission to read and write code and enter it in **Remote access** (a username is optional; forges accept any name with a token). The token is never shown again. Leave the field blank to keep it, or tick *Remove the saved token*. Do not put credentials in the URL.
- **SSH** (`ssh://git@host:port/org/repo.git` or `git@host:org/repo.git`): saving the project generates a **deploy key**. Copy it from the project page and add it to the repository on your git server, with write access if pushing is on. The server's host key is pinned on first connection; if the server is re-keyed, click **Forget host key**. git never uses the access token with an SSH remote; you can still save one so that agents can read a private repository's [issues and pull requests](agent-tools.md#issue-and-pull-request-tools). A token that can only read issues and pull requests is enough.

Click **Check connection** (or **Prepare repository** for a local one) on the project page to test the URL and credentials without waiting for a run. If saving fails, for example because of a wrong token, the run page shows the error with a **Save again** button. The run itself still counts as succeeded.

## Download as zip

The **Download** button at the top of every project tab saves the project's files as a zip, so you can grab the latest result without opening your git server or cloning anything. It serves the branch of the **latest successful run that was saved**, or the default branch when no run has been saved yet. The *Git repository* panel on the Git configuration tab offers both explicitly: **Latest run #N** and the branch new runs start from (`main`, or `origin/main` when a remote's default branch is newer than Copperforge's) with its commit.

- The zip is named `<project>-<branch>-<commit>.zip` and holds one top folder with the files at that commit; executable bits and symlinks are kept, submodules are left out.
- Downloads never contact the remote: a remote's default branch is as of the last fetch (a run, an import or **Check connection** fetches it). Before the first fetch, or for a local repository that was never prepared, the page says there is nothing to download yet.
- Any saved run can be downloaded with `/projects/<id>/download?run=<run id>`, and the default branch with `?ref=base`. Downloads are capped at 512 MiB of files; clone larger repositories instead. Each download is recorded in the project's log.

A local repository lives in the Docker volume; [Deployment](../deployment.md#getting-a-local-repository-out) shows how to clone it. Deleting a project deletes its repository inside Copperforge but never touches the remote.
