# Troubleshooting

Common messages and what to do about them.

## Symptoms and fixes

| Symptom | Fix |
|---|---|
| Step fails with "no Anthropic API key configured" | Set `ANTHROPIC_API_KEY` or add a key in Settings. |
| `Anthropic API 401 … the API key was rejected` | The key is wrong or revoked. |
| `404 … model or resource not found` | The agent's model ID is wrong or not enabled for your account. |
| `429 … rate limited` | Lower `AGENTFLOW_WORKERS` or raise your rate limits. |
| "output was cut off at the agent's max output tokens" | Raise *Max output tokens* on the agent, then **Retry**. |
| "the model kept calling tools past the request limit" or "the agent ran short of model requests" | Give the step a smaller task or split it over several steps; see [request limit](agent-tools.md#request-limit). |
| "Claude declined this request (safety refusal…)" | Rephrase the input or template. Keep fallbacks enabled in Settings. |
| Live output appears only at the end | The reverse proxy is buffering `/runs/{id}/events`; see [deployment](../deployment.md#reverse-proxy). |
| "Invalid or missing CSRF token" | The session expired or rotated; reload the page. |
| "Push failed: push failed: authentication required" | Add or fix the access token (HTTPS) or add the deploy key with write access (SSH), then click **Push to remote…** again. |
| "the SSH host key for … changed" | Confirm the server was re-keyed, then click **Forget host key** on the project page. |
| "the remote has no branch …" | The project's default branch does not exist on the remote; fix the branch name, or click **Import from repository** to use the remote's default branch. |
| Import: "connect to the remote: repository not found" or "authentication required" | Check the URL. For a private HTTPS repository, add an access token on the project's edit page; for SSH, add the deploy key. Then click **Import from repository**. |
| A step shows *skipped: condition was false* | Expected when its **Run only if** condition is false. Check the run's variables at the top of the run page. |
