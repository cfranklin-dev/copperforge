// Package copperforge embeds the source of the coppersmith node agent
// (issue #126). Copperforge builds the agent on demand, in a container on
// the sandbox runner, from this source (internal/nodes.Builder), so the
// binaries always match the running Copperforge. Only the packages the
// agent imports are embedded; test files are left out of the build input.
package copperforge

import "embed"

// AgentSource holds go.mod, go.sum and the agent's packages.
//
//go:embed go.mod go.sum cmd/coppersmith internal/nodeagent internal/nodeproto
var AgentSource embed.FS
