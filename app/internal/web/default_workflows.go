package web

import (
	"context"
	"errors"
	"fmt"

	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// blueprintSteps turns a blueprint into workflow steps. Blueprints use only
// the built-in agents (issue #122), which are created here if they are
// missing, so a blueprint always resolves.
func (s *Server) blueprintSteps(ctx context.Context, bp seed.Blueprint) ([]store.Step, error) {
	var steps []store.Step
	ids := map[string]int64{}
	for _, bs := range bp.Steps {
		if bs.Kind != "" { // a commit, merge, ... step: no agent
			steps = append(steps, store.Step{Name: bs.Name, Kind: bs.Kind, PromptTemplate: bs.Template, RequiresApproval: bs.Approval})
			continue
		}
		if bs.Builtin != "" { // a built-in profile, no agent (issue #122)
			steps = append(steps, store.Step{Name: bs.Name, Builtin: bs.Builtin, PromptTemplate: bs.Template, RequiresApproval: bs.Approval, RepoAccess: bs.RepoAccess, NodeTools: bs.NodeTools})
			continue
		}
		aid, ok := ids[bs.Agent]
		if !ok {
			var err error
			if aid, err = s.builtinAgentID(ctx, bs.Agent); err != nil {
				return nil, err
			}
			ids[bs.Agent] = aid
		}
		steps = append(steps, store.Step{Name: bs.Name, AgentID: aid, PromptTemplate: bs.Template, RequiresApproval: bs.Approval, RepoAccess: bs.RepoAccess, NodeTools: bs.NodeTools})
	}
	return steps, nil
}

// builtinAgentID returns the ID of the built-in agent with key, creating it
// from its definition when it does not exist (startup creates them; this
// covers anything that runs before, and tests).
func (s *Server) builtinAgentID(ctx context.Context, key string) (int64, error) {
	a, err := s.store.BuiltinAgent(ctx, key)
	if err == nil {
		return a.ID, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return 0, err
	}
	def, ok := seed.BuiltinAgent(key)
	if !ok {
		return 0, fmt.Errorf("unknown built-in agent %q", key)
	}
	if _, err := s.store.EnsureBuiltinAgent(ctx, def); err != nil {
		return 0, err
	}
	a, err = s.store.BuiltinAgent(ctx, key)
	return a.ID, err
}

// seedTicketWorkflows gives a newly created project the shared Quick bug fix
// and Quick feature workflows (issue #122), started by bug and feature
// tickets (issue #74), so a ticket of either type is coded, committed,
// merged and closed without a person stepping in. It never fails project
// creation: problems are logged to the project.
func (s *Server) seedTicketWorkflows(ctx context.Context, projectID int64) {
	if _, _, err := s.ensureGlobalWorkflows(ctx, projectID); err != nil {
		s.log.Error("seed global workflows", "project", projectID, "err", err)
		_ = s.store.AddProjectEvent(ctx, projectID, "warn", "workflow.seed_failed", fmt.Sprintf("Built-in workflows were not all added: %v", err))
	}
}
