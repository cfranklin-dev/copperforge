# Webhooks and schedules

Start workflows from your git server, from CI or on a timetable.

## Webhooks

Each workflow has a **Webhook trigger** panel. Enable it, then send `POST` requests to the URL shown there.

**Authentication** uses one of:

- `X-AgentFlow-Token: <token>`
- `Authorization: Bearer <token>`
- the token as the webhook **secret** in GitHub, Gitea or Forgejo (verified with the HMAC-SHA256 `X-Hub-Signature-256`, `X-Gitea-Signature` or `X-Forgejo-Signature` header)

**Body → run input:**

| Body | Input |
|---|---|
| `{"input": "…", "variables": {"mode": "full"}}` | that string; `variables` (optional) sets workflow variables |
| plain text | the text |
| push event | repository, branch, pusher, commit list and compare link |
| issue event (`opened`/`reopened`) | issue number, title, URL and body |
| other JSON | pretty-printed JSON |

`variables` accepts strings, numbers and booleans. An unknown variable name or a value outside a variable's choices is rejected with `400` and no run starts. Push and issue events carry no variables, so their runs use the defaults.

`ping` events, closed issues, pushes with no commits, and pushes to Copperforge's own `agentflow/*` branches are acknowledged without starting a run. A started run returns `202 {"status":"queued","run_id":…,"url":…}`.

```sh
curl -X POST https://agentflow.example.com/hooks/workflows/1 \
  -H "X-AgentFlow-Token: $TOKEN" -H "Content-Type: application/json" \
  -d '{"input": "Nightly: review dependency updates in go.mod"}'
```

**Forgejo/Gitea**: Repository → Settings → Webhooks → *Forgejo*. Use the target URL from the panel, content type `application/json`, the token as **Secret**, and push or issue events.
**GitHub**: Settings → Webhooks. Use the URL, content type `application/json`, and the token as **Secret**.
**CI**: call it with curl from a pipeline step, for example after tests pass, to draft release notes.

Each workflow allows at most 10 queued runs. Further requests get `429` until the queue drains. Use **Rotate** to invalidate a leaked token.

## Scheduled runs

Each workflow page also has a **Schedule** panel for runs that should happen on their own, such as a nightly dependency audit, a weekly docs refresh or a daily triage of open issues. Pick how often it repeats, all in **UTC**:

| Repeat | Example | Fires |
|---|---|---|
| Every N hours (1 to 168) | `6` | 6 hours after the schedule was saved or resumed, then every 6 hours after the last slot |
| Daily at a time | `02:30` | every day at 02:30 UTC |
| Cron expression | `0 9 * * 1-5` | five fields: minute, hour, day of month, month, weekday (0 or 7 = Sunday); `*`, lists, ranges and `*/n` steps. When both day of month and weekday are set, either matching is enough, as in classic cron |

Set the **run input** and the **variable values** every scheduled run uses; they are checked against the workflow's variables when you save. Scheduled runs have trigger `schedule` and queue like any other run (one run per project at a time). The panel shows the next run (UTC, and how long until then), a link to the last run, and why the last firing started nothing, if it did not: like webhooks, a schedule queues no run while 10 runs of the workflow are already waiting, and a run cannot start when the workflow has no steps or a saved variable value is no longer valid (the schedule then waits for its next slot; fix it and save again). **Pause** stops it; **Resume** continues from the next slot after now. Slots missed while the app was down are not caught up: one run fires shortly after start-up and the schedule continues from there. Cloning a workflow does not copy its schedule.
