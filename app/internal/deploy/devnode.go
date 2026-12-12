package deploy

import (
	"context"
	"fmt"
	"strings"

	"copperforge/internal/llm"
)

// Dev node checks for agents (issue #128): agent steps with dev node tools
// get the troubleshooter's read-only diagnostics (Diagnostics) on the
// project's dev node under the name DevNodeCheck, run the same way: fixed,
// validated commands as the coppersmith user, output capped and scrubbed.

// DevNodeCheck is the name of the agents' check tool.
const DevNodeCheck = "dev_node_check"

// DevNodeCheckTool is the check tool's definition.
func DevNodeCheckTool() llm.Tool {
	t := DiagnosticTool()
	t.Name = DevNodeCheck
	t.Description = strings.Replace(t.Description, "Run one read-only diagnostic on the node,",
		"Run one read-only diagnostic on the project's dev node (the app's directory there is the deploy directory),", 1)
	return t
}

// NodeChecks runs one step's checks on a node, at most limit of them.
type NodeChecks struct {
	srv   *server
	limit int
	used  int
}

// NodeChecks returns a check runner for a node; dir is the app directory's
// absolute path there and secrets are scrubbed from every output.
func (p *Pipeline) NodeChecks(nodeID int64, dir string, secrets []string, limit int) *NodeChecks {
	return &NodeChecks{srv: &server{tool: DevNodeCheck, p: p, nodeID: nodeID, dir: dir, secrets: secrets, log: &troubleLog{}}, limit: limit}
}

// Run executes one check call.
func (c *NodeChecks) Run(ctx context.Context, call llm.ToolCall) llm.ToolResult {
	c.srv.mu.Lock()
	c.used++
	over := c.used > c.limit
	c.srv.mu.Unlock()
	if over {
		return llm.ToolResult{Content: fmt.Sprintf("This step has used its %d dev node checks.", c.limit), IsError: true}
	}
	return c.srv.run(ctx, call)
}
