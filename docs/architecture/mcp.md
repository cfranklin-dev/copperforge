# MCP server internals

How the MCP endpoint is authenticated and what its tools may do.

## Design

`POST /mcp` serves the Model Context Protocol over HTTP for Claude Code and other clients. Package `mcp` is the protocol: stateless, one JSON reply per request, no event stream (GET answers 405), the `initialize` handshake of the 2025 revisions. A client that tries a newer revision first gets "method not found" and falls back. `web/mcp.go` is sign-in and Settings, `web/mcp_tools.go` the tools.

- **Access**: off by default (`settings.mcp_enabled`; 404 while off). Each request needs a bearer token from `mcp_tokens` (SHA-256 only, shown once), which acts as the administrator who made it; the owner's administrator flag is read per request. Cookies are ignored, so the route needs no CSRF token, and a request with another site's `Origin` is refused.
- **Acting**: tools that change something post the form of the matching button to the app's own route (`Server.act`, through the mux with the token owner's session) and read the outcome from its flash message, error page and redirect. Confirmation flags, import locks, push permission, after-merge work and audit events therefore exist once. The exceptions have no button: `commit_files`, `create_ticket` and `start_ticket_work`.
- **File changes** go through `gitrepo.BranchWorkspace` and land as one commit on an `agentflow/mcp-…` branch, never on dev or prod, and are never pushed by that tool.
- **Deployments** are always security-reviewed (triggers `mcp` for prod, `dev-agent` for dev), even when the project skips reviews, because an agent may act on untrusted text. A dev deployment that has to wait for another one remembers this (`project_deployments.dev_agent`). The override of a blocked review is not offered.
- **Reading**: results are built from named fields, never whole store structs, so tokens and keys cannot slip in (`TestMCPNoSecrets`). Ticket text is marked as data, and the ticket prompt only names the ticket.
