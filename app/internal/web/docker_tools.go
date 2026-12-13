package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/engine"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// Container template proposals by runs (issue #143): agent steps with
// repository access of a project that deploys to nodes get
// propose_container_template. Its input is the structured template (no
// compose YAML), validated like the Docker tab's form; a valid one is
// stored as a pending proposal and changes nothing until an administrator
// accepts it. Ticket text reaches a run only through the existing ticket
// paths, so this adds no path for it.

const (
	proposeTemplateTool = "propose_container_template"
	// maxStepProposals bounds one step's proposals.
	maxStepProposals = 3
)

// templateTools implements engine.StepTools.
type templateTools struct{ s *Server }

// Open implements engine.StepTools: the tool for projects that deploy to
// nodes, none for others.
func (t templateTools) Open(ctx context.Context, run store.Run, _ store.RunStep) engine.ToolSession {
	cfg, err := t.s.store.GetDeployConfig(ctx, run.ProjectID)
	if err != nil || cfg.Target != store.TargetNode {
		return nil
	}
	return &templateSession{s: t.s, runID: run.ID, projectID: run.ProjectID, reconcile: run.Trigger == store.TriggerReconcile}
}

// templateSession is one step's proposal tool.
type templateSession struct {
	s         *Server
	runID     int64
	projectID int64
	reconcile bool // a Reconcile run (issue #178): it tests the containers the administrator confirmed

	mu    sync.Mutex
	count int
}

// templateSchema is the tool's JSON Schema for a template (package
// compose's fields; unknown fields are refused when parsing).
func templateSchema() map[string]any {
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	boolean := map[string]any{"type": "boolean"}
	strs := map[string]any{"type": "array", "items": str}
	name := map[string]any{"type": "string", "description": "lowercase letter, then lowercase letters and digits (at most 30)"}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"services"},
		"properties": map[string]any{
			"postgres": map[string]any{"type": "integer", "description": fmt.Sprintf("managed PostgreSQL major version (one of %v), 0 or absent = none; never change it once set (the node refuses)", deploy.PostgresVersions)},
			"volumes": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"},
				"properties": map[string]any{"name": name, "legacy": map[string]any{"type": "boolean", "description": "keep the old single-container volume name (only for the volume named data that already has it)"}}}},
			"networks": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"name"},
				"properties": map[string]any{"name": name, "internal": boolean}}},
			"services": map[string]any{"type": "array", "items": map[string]any{
				"type": "object", "additionalProperties": false, "required": []string{"name", "source"},
				"properties": map[string]any{
					"name":       name,
					"preset":     map[string]any{"type": "string", "description": "keep the current value when changing a service"},
					"source":     map[string]any{"type": "string", "enum": []string{compose.SourceBuild, compose.SourceImage}},
					"image":      map[string]any{"type": "string", "description": "for source image, e.g. redis:8-alpine"},
					"context":    map[string]any{"type": "string", "description": "for source build: folder of the repository, . = root"},
					"dockerfile": map[string]any{"type": "string", "description": "relative to the context, default Dockerfile"},
					"command":    map[string]any{"type": "array", "items": str, "description": "argv replacing the image's command"},
					"restart":    map[string]any{"type": "string", "enum": []string{"unless-stopped", "always", "on-failure", "no"}},
					"ports": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"container"},
						"properties": map[string]any{"container": integer, "protocol": map[string]any{"type": "string", "enum": []string{"tcp", "udp"}},
							"public": boolean, "prod": map[string]any{"type": "integer", "description": "public host port on the prod node"},
							"dev": map[string]any{"type": "integer", "description": "public host port on the dev node (0 = prod's)"}, "primary": boolean}}},
					"mounts": map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"kind", "target"},
						"properties": map[string]any{"kind": map[string]any{"type": "string", "enum": []string{compose.MountVolume, compose.MountTmpfs, compose.MountRepo}},
							"source": map[string]any{"type": "string", "description": "volume name (declared in volumes), or repository path for repo (read-only)"},
							"target": map[string]any{"type": "string", "description": "absolute path in the container"}, "read_only": boolean}}},
					"networks":   strs,
					"env":        map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": false, "required": []string{"key", "value"}, "properties": map[string]any{"scope": map[string]any{"type": "string", "enum": []string{compose.ScopeAll, compose.ScopeDev, compose.ScopeProd}}, "key": str, "value": str}}},
					"env_file":   map[string]any{"type": "boolean", "description": "read the app directory's .env (secrets an administrator sets on the project's .env tab)"},
					"database":   map[string]any{"type": "boolean", "description": "use the managed database (needs postgres)"},
					"depends_on": strs,
					"memory_mb":  integer,
				},
			}},
		},
	}
}

// Tools implements engine.ToolSession.
func (t *templateSession) Tools() []llm.Tool {
	return []llm.Tool{{
		Name: proposeTemplateTool,
		Description: "Propose a new container template for this project: the complete list of services, volumes, networks and the managed database its app runs with on the nodes " +
			"(it replaces the current template as a whole). Copperforge validates it and stores it as a proposal; an administrator accepts or rejects it on the project's Docker tab, " +
			"and nothing changes before that. Privileged mode, host networking, devices and host paths cannot be expressed; secrets belong in the app's .env (the project's .env tab, which only administrators see), never in env.",
		Properties: map[string]any{
			"summary":  map[string]any{"type": "string", "description": "why this template: what changes and what for (shown to the administrator)"},
			"template": templateSchema(),
		},
		Required: []string{"summary", "template"},
	}}
}

// Instructions implements engine.ToolSession.
func (t *templateSession) Instructions() string {
	var b strings.Builder
	b.WriteString("\n\n<container_template>\nThe project's containers on its nodes come from its container template (Docker tab), compiled by Copperforge into " +
		compose.BaseFile + " and the per-environment files; editing those files does nothing (they are overwritten). To change the containers, call " +
		proposeTemplateTool + " with the complete new template; an administrator accepts or rejects it.")
	if cur, err := t.s.store.GetContainerTemplate(context.Background(), t.projectID); err == nil {
		b.WriteString(" The current template:\n")
		b.WriteString(cur.Spec.JSON())
	} else {
		b.WriteString(" The project has no template yet.")
	}
	if cur, ok := t.s.store.ReconcileTemplate(context.Background(), t.projectID); t.reconcile && ok {
		b.WriteString("\nThis reconcile tests these containers instead, which the administrator confirmed; a different proposal is only used once the administrator continues with it in a new run:\n" + cur.JSON())
	}
	fmt.Fprintf(&b, "\nAt most %d proposals per step.\n</container_template>", maxStepProposals)
	return b.String()
}

// IsTool implements engine.ToolSession.
func (t *templateSession) IsTool(name string) bool { return name == proposeTemplateTool }

// Run implements engine.ToolSession.
func (t *templateSession) Run(ctx context.Context, call llm.ToolCall) llm.ToolResult {
	// Only stored proposals count: an invalid one can be fixed and sent
	// again (the step's tool turns bound the attempts).
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.count >= maxStepProposals {
		return llm.ToolResult{Content: fmt.Sprintf("This step has made its %d proposals.", maxStepProposals), IsError: true}
	}
	var in struct {
		Summary  string          `json:"summary"`
		Template json.RawMessage `json:"template"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil || len(in.Template) == 0 {
		return llm.ToolResult{Content: "Give summary and template.", IsError: true}
	}
	spec, err := compose.Parse(in.Template)
	if err == nil && spec.Postgres != 0 && !deploy.ValidPostgresMajor(spec.Postgres) {
		err = fmt.Errorf("PostgreSQL %d is not offered (choose one of %v)", spec.Postgres, deploy.PostgresVersions)
	}
	if err != nil {
		return llm.ToolResult{Content: "The template is not valid; fix it and call the tool again: " + err.Error(), IsError: true}
	}
	bg := context.WithoutCancel(ctx)
	id, err := t.s.store.CreateTemplateProposal(bg, store.TemplateProposal{ProjectID: t.projectID, RunID: t.runID, Source: store.ProposalFromRun,
		Summary: in.Summary, Spec: spec})
	switch {
	case errors.Is(err, store.ErrTooManyProposals):
		return llm.ToolResult{Content: err.Error(), IsError: true}
	case err != nil:
		return llm.ToolResult{Content: "The proposal could not be saved: " + err.Error(), IsError: true}
	}
	t.count++
	_ = t.s.store.AddProjectEvent(bg, t.projectID, "info", "docker.proposal",
		fmt.Sprintf("Run #%d proposed a container template (#%d)", t.runID, id))
	return llm.ToolResult{Content: fmt.Sprintf("Proposal #%d recorded. An administrator accepts or rejects it on the project's Docker tab; nothing changes until then.", id),
		Summary: fmt.Sprintf("proposed container template #%d", id)}
}
