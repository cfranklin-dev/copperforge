# Updating, backups and diagnostics

Look after the Copperforge instance itself.

## Update Copperforge

**Settings → Copperforge updates** checks your git checkout on the host for new commits and, after you confirm, fast-forwards it, rebuilds the image and restarts Copperforge. **Check for updates** lists the new commits (and warns about local changes on the host); **Update and restart** asks for confirmation and shows the build output, and the card reconnects by itself after the restart. It needs the host updater to be set up once: see [Updating Copperforge](../deployment.md#updating-copperforge).

## Export and import the instance

**Settings → Export and import** moves a whole Copperforge to another machine, or keeps a backup of it. **Download export** asks for a passphrase (twice, at least 12 characters) and downloads one encrypted `.tar.gz.enc` file holding the database (projects, workflows, agents, runs, tickets, users, nodes and every setting, including the stored API key, access tokens, deploy keys and the projects' `.env` files) and every project's git repository. Keep the passphrase: the file cannot be opened without it. The environment file (`docker/.env`) is not part of it.

**Import and restart** replaces **all** data on the instance with such a file: enter its passphrase, tick *Replace all data on this instance*, choose the file and confirm. The file is checked first (wrong passphrase, a cut-off or changed file, or an export from a newer Copperforge are refused, and nothing changes). Copperforge then restarts and puts the import in place, keeping the replaced data in `restore-previous` in the data volume. Everyone signs in again afterwards. Until the restart happens the Settings page shows the waiting import and can cancel it. Details for operators: [Backups](../deployment.md#backups).

## Diagnostics

**Settings → Diagnostics → Download diagnostics** downloads a `.tar.gz` to attach to a bug report: Copperforge's last 5,000 log lines (kept in memory since the last start; the container's stdout has the full log), the latest 500 audit events, the latest 200 runs with their errors, each project's latest deployments with the logs of recent failed ones, and for every node its state, setup log and facts. For each node whose agent is connected it also runs the troubleshooter's fixed read-only checks through the agent as `coppersmith` (system, coppersmith's rootless Docker, its containers, listening ports, and the status and journal of the `coppersmith` agent unit) and adds the node's monitored logs; nothing else runs on the node. Every secret Copperforge stores (API key, access and Cloudflare tokens, deploy keys, webhook and sync tokens, notification URLs and tokens) is replaced with `[secret]`, and database passwords by shape, but application and service logs can still hold secrets an app writes there: look through the files before sharing them. Each download is logged.
