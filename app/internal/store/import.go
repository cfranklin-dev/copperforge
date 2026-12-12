package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// ImportedWorkflow is a validated workflow from an export file (issue #95).
// Steps reference agents by NewAgents index or existing agent ID, and other
// workflows of the same import by index.
type ImportedWorkflow struct {
	Workflow  Workflow
	Variables []Variable
	Steps     []Step
	// StepAgents[i] is the agent of step i: an existing agent ID (> 0), or
	// -(n+1) for NewAgents[n]; 0 for steps that call no model.
	StepAgents []int64
	// StepSubs[i] lists the sub-workflows of a workflows step: existing
	// workflow IDs (> 0) or -(n+1) for workflow n of this import.
	StepSubs [][]int64
}

// ImportWorkflows creates agents and workflows from an export file in one
// transaction, so a failure leaves nothing behind. It returns the new
// workflow IDs in order. Webhooks start disabled with fresh tokens.
func (s *Store) ImportWorkflows(ctx context.Context, projectID int64, newAgents []Agent, wfs []ImportedWorkflow) ([]int64, error) {
	ids := make([]int64, len(wfs))
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		agentIDs := make([]int64, len(newAgents))
		for i, a := range newAgents {
			res, err := tx.ExecContext(ctx, `INSERT INTO agents
				(name, role, model, effort, max_tokens, system_prompt, chat_enabled, skip_base_prompt, base_modules, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
				a.Name, a.Role, a.Model, a.Effort, a.MaxTokens, a.SystemPrompt, boolInt(a.SkipBasePrompt), baseModules(a.BaseModules), now, now)
			if err != nil {
				return fmt.Errorf("agent %q: %w", a.Name, mapErr(err))
			}
			if agentIDs[i], err = res.LastInsertId(); err != nil {
				return err
			}
		}
		for i, w := range wfs {
			steps := make([]Step, len(w.Steps))
			for j, st := range w.Steps {
				st.SubWorkflows = "" // set below, once every workflow has an ID
				st.AgentID = 0
				if ref := w.StepAgents[j]; ref > 0 {
					st.AgentID = ref
				} else if ref < 0 {
					st.AgentID = agentIDs[-ref-1]
				}
				steps[j] = st
			}
			w.Workflow.ProjectID = projectID
			id, err := s.insertWorkflow(ctx, tx, w.Workflow, steps)
			if err != nil {
				return fmt.Errorf("workflow %q: %w", w.Workflow.Name, mapErr(err))
			}
			ids[i] = id
			for pos, v := range w.Variables {
				if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_variables
					(workflow_id, position, name, default_value, description, choices, created_at, updated_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, pos+1, v.Name, v.Default, v.Description, joinChoices(v.Choices), now, now); err != nil {
					return fmt.Errorf("workflow %q, variable %q: %w", w.Workflow.Name, v.Name, mapErr(err))
				}
			}
		}
		for i, w := range wfs {
			for j, subs := range w.StepSubs {
				if len(subs) == 0 {
					continue
				}
				list := make([]string, len(subs))
				for k, ref := range subs {
					if ref < 0 {
						ref = ids[-ref-1]
					}
					list[k] = strconv.FormatInt(ref, 10)
				}
				if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET sub_workflows = ? WHERE workflow_id = ? AND position = ?`,
					strings.Join(list, ","), ids[i], j+1); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}
