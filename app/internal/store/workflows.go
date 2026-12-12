package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"

	"copperforge/internal/profile"
)

// Workflow is an ordered pipeline of agent steps belonging to a project.
type Workflow struct {
	ID             int64
	ProjectID      int64
	ProjectName    string
	Name           string
	Description    string
	WebhookToken   string
	WebhookEnabled bool
	CostCapUSD     float64 // per-run spend cap at list price (issue #92); 0 = none
	// GlobalKey marks a project's copy of a shared workflow defined in
	// code (issue #122: GlobalBugFix, GlobalFeature); "" = an ordinary
	// workflow. Global workflows cannot be edited or deleted.
	GlobalKey string
	// Disabled global workflows start no new runs in their project.
	Disabled  bool
	CreatedAt time.Time
	UpdatedAt time.Time

	StepCount     int
	LastRunID     int64
	LastRunStatus string
	LastRunAt     *time.Time
}

// Keys of the global workflows (issue #122). Quick bug fix and Quick
// feature are listed with each project's workflows; the internal ones
// (Resolve merge conflict, Update docs, Initial build, Import, Reconcile) are hidden from lists and run
// built-in profiles instead of agents.
const (
	GlobalBugFix    = "bugfix"
	GlobalFeature   = "feature"
	GlobalResolve   = "resolve"
	GlobalDocs      = "docs"
	GlobalBuild     = "build"     // Initial build: the new-project wizard's first build (issue #125)
	GlobalImport    = "import"    // Import: the import wizard's rework and verification (issue #170)
	GlobalReconcile = "reconcile" // Reconcile: a reconcile's rework and verification (issue #178)
)

// internalKeys is the SQL list of internal global keys.
const internalKeys = `('resolve', 'docs', 'build', 'import', 'reconcile')`

// IsInternal reports whether w is an internal workflow (issue #122).
func (w Workflow) IsInternal() bool {
	return w.GlobalKey == GlobalResolve || w.GlobalKey == GlobalDocs || w.GlobalKey == GlobalBuild || w.GlobalKey == GlobalImport || w.GlobalKey == GlobalReconcile
}

// ErrWorkflowDisabled is returned when starting a run of a disabled
// workflow (issue #122).
var ErrWorkflowDisabled = errors.New("workflow is disabled")

// ErrGlobalWorkflow is returned when deleting or changing a global
// workflow, which only its definition in code may change (issue #122).
var ErrGlobalWorkflow = errors.New("built-in workflows cannot be changed or deleted")

// IsGlobal reports whether w is a built-in global workflow (issue #122).
func (w Workflow) IsGlobal() bool { return w.GlobalKey != "" }

// Step is one stage of a workflow.
type Step struct {
	ID               int64
	WorkflowID       int64
	Position         int
	Name             string
	AgentID          int64
	AgentName        string
	AgentModel       string
	PromptTemplate   string
	RequiresApproval bool
	Condition        string // template expression; the step runs only when true (empty = always)
	RepoAccess       string // repository tools: "" (none), RepoRead or RepoWrite (issue #23)
	Kind             string // StepAgent (default), StepCommit (issue #19), StepMerge (issue #35), StepCloseTicket (issue #36) or StepWorkflows (issue #48)
	// Builtin names the profile (package profile) an agent step runs
	// instead of an agent (issue #122); AgentID is then 0.
	Builtin string
	// Batch sends an agent step without repository tools through the
	// Message Batches API: half price, but it may take minutes to hours
	// (issue #61).
	Batch bool
	// SubWorkflows are the IDs of the workflows a StepWorkflows step runs
	// in parallel, comma-separated (issue #48).
	SubWorkflows string
	// NodeTools gives an agent step with repository access the dev node
	// tools (issue #128; stored in the sandbox column, which gave it issue
	// #97's sandbox tools before).
	NodeTools bool
	// Command is the named project command a StepTest step ran; with
	// AllowFailure a failing command did not fail the step. Test steps were
	// removed with sandboxes (issue #128): kept for existing rows only.
	Command      string
	AllowFailure bool
}

// Step kinds.
const (
	StepAgent  = "agent"  // a model call by the step's agent
	StepCommit = "commit" // commits the run's pending repository changes; no agent
	StepMerge  = "merge"  // merges the run's branch into the default branch; no agent
	// StepCloseTicket closes the ticket that started the run with a note
	// (issue #36); no agent.
	StepCloseTicket = "close_ticket"
	// StepWorkflows runs other workflows of the project in parallel and
	// passes their results on (issue #48); no agent.
	StepWorkflows = "workflows"
	// StepTest runs a named project command in a sandbox with the run's
	// files (issue #97); no agent.
	StepTest = "test"
)

// noModelKind reports whether steps of kind k call no model.
func noModelKind(k string) bool {
	return k == StepCommit || k == StepMerge || k == StepCloseTicket || k == StepWorkflows || k == StepTest
}

// IsCommit reports whether the step is a commit step.
func (st Step) IsCommit() bool { return st.Kind == StepCommit }

// IsMerge reports whether the step is a merge step.
func (st Step) IsMerge() bool { return st.Kind == StepMerge }

// IsCloseTicket reports whether the step is a close-ticket step.
func (st Step) IsCloseTicket() bool { return st.Kind == StepCloseTicket }

// IsWorkflows reports whether the step runs sub-workflows (issue #48).
func (st Step) IsWorkflows() bool { return st.Kind == StepWorkflows }

// IsTest reports whether the step runs a project command (issue #97).
func (st Step) IsTest() bool { return st.Kind == StepTest }

// NoModel reports whether the step calls no model of its own (commit,
// merge, close-ticket, workflows and test steps).
func (st Step) NoModel() bool { return noModelKind(st.Kind) }

// stepKind normalises a kind for storage.
func stepKind(k string) string {
	if noModelKind(k) {
		return k
	}
	return StepAgent
}

// agentRef stores a step's agent, NULL for steps that call no model or run
// a built-in profile.
func agentRef(st Step) any {
	if st.NoModel() || st.AgentID == 0 || builtinRef(st) != "" {
		return nil
	}
	return st.AgentID
}

// builtinRef stores a step's built-in profile: only for agent steps, and
// only a known profile.
func builtinRef(st Step) string {
	if st.NoModel() {
		return ""
	}
	if _, ok := profile.Lookup(st.Builtin); !ok {
		return ""
	}
	return st.Builtin
}

// Repository access levels for steps.
const (
	RepoRead  = "read"
	RepoWrite = "write"
)

// NewWebhookToken returns a random 256-bit hex token.
func NewWebhookToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

const workflowSelect = `SELECT w.id, w.project_id, p.name, w.name, w.description, w.webhook_token, w.webhook_enabled, w.cost_cap_usd,
	w.global_key, w.disabled, w.created_at, w.updated_at,
	(SELECT COUNT(*) FROM workflow_steps s WHERE s.workflow_id = w.id),
	COALESCE(lr.id, 0), COALESCE(lr.status, ''), lr.created_at
	FROM workflows w
	JOIN projects p ON p.id = w.project_id
	LEFT JOIN runs lr ON lr.id = (SELECT MAX(id) FROM runs r WHERE r.workflow_id = w.id)`

func scanWorkflow(sc interface{ Scan(...any) error }) (Workflow, error) {
	var w Workflow
	var lastAt sql.NullTime
	err := sc.Scan(&w.ID, &w.ProjectID, &w.ProjectName, &w.Name, &w.Description, &w.WebhookToken, &w.WebhookEnabled, &w.CostCapUSD,
		&w.GlobalKey, &w.Disabled, &w.CreatedAt, &w.UpdatedAt, &w.StepCount, &w.LastRunID, &w.LastRunStatus, &lastAt)
	w.LastRunAt = nullTime(lastAt)
	return w, err
}

// ListWorkflows returns workflows, optionally filtered by project (0 = all),
// without the internal ones (issue #122; GlobalWorkflow finds those).
func (s *Store) ListWorkflows(ctx context.Context, projectID int64) ([]Workflow, error) {
	q := workflowSelect + ` WHERE w.global_key NOT IN ` + internalKeys
	var args []any
	if projectID > 0 {
		q += ` AND w.project_id = ?`
		args = append(args, projectID)
	}
	q += ` ORDER BY p.name COLLATE NOCASE, w.name COLLATE NOCASE`
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workflow
	for rows.Next() {
		w, err := scanWorkflow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// GetWorkflow returns one workflow.
func (s *Store) GetWorkflow(ctx context.Context, id int64) (Workflow, error) {
	w, err := scanWorkflow(s.db.R.QueryRowContext(ctx, workflowSelect+` WHERE w.id = ?`, id))
	return w, mapErr(err)
}

// CreateWorkflow inserts a workflow (with a fresh webhook token) and its
// initial steps atomically, returning the workflow ID.
func (s *Store) CreateWorkflow(ctx context.Context, w Workflow, steps []Step) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		id, err = s.insertWorkflow(ctx, tx, w, steps)
		return err
	})
	return id, mapErr(err)
}

// insertWorkflow inserts a workflow and its steps inside tx.
func (s *Store) insertWorkflow(ctx context.Context, tx *sql.Tx, w Workflow, steps []Step) (int64, error) {
	now := s.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO workflows
		(project_id, name, description, webhook_token, webhook_enabled, cost_cap_usd, global_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?)`, w.ProjectID, w.Name, w.Description, NewWebhookToken(), w.CostCapUSD, w.GlobalKey, now, now)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := insertSteps(ctx, tx, id, steps, now); err != nil {
		return 0, err
	}
	return id, nil
}

// insertSteps adds steps to a workflow that has none, in order.
func insertSteps(ctx context.Context, tx *sql.Tx, workflowID int64, steps []Step, now time.Time) error {
	for i, st := range steps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_steps
			(workflow_id, position, name, kind, agent_id, builtin, prompt_template, requires_approval, condition, repo_access, batch, sub_workflows,
			sandbox, command, allow_failure, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, workflowID, i+1, st.Name, stepKind(st.Kind), agentRef(st), builtinRef(st), st.PromptTemplate,
			boolInt(st.RequiresApproval), st.Condition, st.RepoAccess, boolInt(st.Batch), st.SubWorkflows,
			boolInt(st.NodeTools), st.Command, boolInt(st.AllowFailure), now, now); err != nil {
			return err
		}
	}
	return nil
}

// ReplaceSteps replaces every step of a workflow (issue #122: syncing a
// global workflow to its definition). Runs keep their own snapshots.
func (s *Store) ReplaceSteps(ctx context.Context, workflowID int64, steps []Step) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM workflow_steps WHERE workflow_id = ?`, workflowID); err != nil {
			return err
		}
		now := s.now()
		if err := insertSteps(ctx, tx, workflowID, steps, now); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, workflowID, now)
	}))
}

// UpdateWorkflow saves name, description, project and spend cap. A global
// workflow keeps its project, name and description (issue #122): only its
// spend cap is saved.
func (s *Store) UpdateWorkflow(ctx context.Context, w Workflow) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET
		project_id = CASE WHEN global_key = '' THEN ? ELSE project_id END,
		name = CASE WHEN global_key = '' THEN ? ELSE name END,
		description = CASE WHEN global_key = '' THEN ? ELSE description END,
		cost_cap_usd = ?, updated_at = ? WHERE id = ?`,
		w.ProjectID, w.Name, w.Description, w.CostCapUSD, s.now(), w.ID)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// DeleteWorkflow removes a workflow with its steps and runs. Global
// workflows are never deleted (ErrGlobalWorkflow; issue #122).
func (s *Store) DeleteWorkflow(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM workflows WHERE id = ? AND global_key = ''`, id)
	if err != nil {
		return mapErr(err)
	}
	if err := affected(res); !errors.Is(err, ErrNotFound) {
		return err
	}
	var n int
	if err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflows WHERE id = ?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrGlobalWorkflow
	}
	return ErrNotFound
}

// GlobalWorkflow returns a project's global workflow with key, or
// ErrNotFound (issue #122).
func (s *Store) GlobalWorkflow(ctx context.Context, projectID int64, key string) (Workflow, error) {
	w, err := scanWorkflow(s.db.R.QueryRowContext(ctx, workflowSelect+` WHERE w.project_id = ? AND w.global_key = ?`, projectID, key))
	return w, mapErr(err)
}

// SetWorkflowGlobal turns an existing workflow into a project's global
// workflow with key, name and description (issue #122: adopting an
// unedited copy of the blueprint). Its runs, webhook and schedule stay.
func (s *Store) SetWorkflowGlobal(ctx context.Context, id int64, key, name, description string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET global_key = ?, name = ?, description = ?, updated_at = ? WHERE id = ?`,
		key, name, description, s.now(), id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// SyncGlobalWorkflow sets a global workflow's name and description to its
// definition's (issue #122).
func (s *Store) SyncGlobalWorkflow(ctx context.Context, id int64, name, description string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET name = ?, description = ?, updated_at = ? WHERE id = ? AND global_key <> ''`,
		name, description, s.now(), id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// SetWorkflowDisabled turns a global workflow off or on for its project
// (issue #122). Ordinary workflows give ErrNotFound.
func (s *Store) SetWorkflowDisabled(ctx context.Context, id int64, disabled bool) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET disabled = ?, updated_at = ? WHERE id = ? AND global_key <> ''`,
		boolInt(disabled), s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetWebhookEnabled toggles the webhook trigger.
func (s *Store) SetWebhookEnabled(ctx context.Context, id int64, enabled bool) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET webhook_enabled = ?, updated_at = ? WHERE id = ?`, boolInt(enabled), s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// RotateWebhookToken replaces the webhook token and returns the new one.
func (s *Store) RotateWebhookToken(ctx context.Context, id int64) (string, error) {
	tok := NewWebhookToken()
	res, err := s.db.W.ExecContext(ctx, `UPDATE workflows SET webhook_token = ?, updated_at = ? WHERE id = ?`, tok, s.now(), id)
	if err != nil {
		return "", err
	}
	return tok, affected(res)
}

const stepSelect = `SELECT s.id, s.workflow_id, s.position, s.name, COALESCE(s.agent_id, 0), COALESCE(a.name, ''), COALESCE(a.model, ''), s.builtin,
	s.prompt_template, s.requires_approval, s.condition, s.repo_access, s.kind, s.batch, s.sub_workflows, s.sandbox, s.command, s.allow_failure
	FROM workflow_steps s LEFT JOIN agents a ON a.id = s.agent_id`

func scanStep(sc interface{ Scan(...any) error }) (Step, error) {
	var st Step
	err := sc.Scan(&st.ID, &st.WorkflowID, &st.Position, &st.Name, &st.AgentID, &st.AgentName, &st.AgentModel, &st.Builtin, &st.PromptTemplate, &st.RequiresApproval,
		&st.Condition, &st.RepoAccess, &st.Kind, &st.Batch, &st.SubWorkflows, &st.NodeTools, &st.Command, &st.AllowFailure)
	if p, ok := profile.Lookup(st.Builtin); ok {
		st.AgentName, st.AgentModel = p.Name, p.Model
	}
	return st, err
}

// ListSteps returns a workflow's steps in order.
func (s *Store) ListSteps(ctx context.Context, workflowID int64) ([]Step, error) {
	rows, err := s.db.R.QueryContext(ctx, stepSelect+` WHERE s.workflow_id = ? ORDER BY s.position, s.id`, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Step
	for rows.Next() {
		st, err := scanStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// GetStep returns one step, scoped to its workflow.
func (s *Store) GetStep(ctx context.Context, workflowID, stepID int64) (Step, error) {
	st, err := scanStep(s.db.R.QueryRowContext(ctx, stepSelect+` WHERE s.workflow_id = ? AND s.id = ?`, workflowID, stepID))
	return st, mapErr(err)
}

// CreateStep appends a step to the end of the workflow.
func (s *Store) CreateStep(ctx context.Context, st Step) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var pos int
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1 FROM workflow_steps WHERE workflow_id = ?`, st.WorkflowID).Scan(&pos); err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO workflow_steps
			(workflow_id, position, name, kind, agent_id, prompt_template, requires_approval, condition, repo_access, batch, sub_workflows,
			sandbox, command, allow_failure, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, st.WorkflowID, pos, st.Name, stepKind(st.Kind), agentRef(st), st.PromptTemplate,
			boolInt(st.RequiresApproval), st.Condition, st.RepoAccess, boolInt(st.Batch), st.SubWorkflows,
			boolInt(st.NodeTools), st.Command, boolInt(st.AllowFailure), now, now)
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, st.WorkflowID, now)
	})
	return id, mapErr(err)
}

// UpdateStep saves a step's fields (not its position).
func (s *Store) UpdateStep(ctx context.Context, st Step) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		res, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET name = ?, kind = ?, agent_id = ?, prompt_template = ?, requires_approval = ?,
			condition = ?, repo_access = ?, batch = ?, sub_workflows = ?, sandbox = ?, command = ?, allow_failure = ?, updated_at = ?
			WHERE id = ? AND workflow_id = ?`, st.Name, stepKind(st.Kind), agentRef(st), st.PromptTemplate, boolInt(st.RequiresApproval),
			st.Condition, st.RepoAccess, boolInt(st.Batch), st.SubWorkflows, boolInt(st.NodeTools), st.Command, boolInt(st.AllowFailure), now, st.ID, st.WorkflowID)
		if err != nil {
			return err
		}
		if err := affected(res); err != nil {
			return err
		}
		return touchWorkflow(ctx, tx, st.WorkflowID, now)
	}))
}

// DeleteStep removes a step and renumbers the remaining ones.
func (s *Store) DeleteStep(ctx context.Context, workflowID, stepID int64) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM workflow_steps WHERE id = ? AND workflow_id = ?`, stepID, workflowID)
		if err != nil {
			return err
		}
		if err := affected(res); err != nil {
			return err
		}
		return renumber(ctx, tx, workflowID, s.now())
	}))
}

// MoveStep moves a step one position up (delta -1) or down (+1).
func (s *Store) MoveStep(ctx context.Context, workflowID, stepID int64, delta int) error {
	return mapErr(s.tx(ctx, func(tx *sql.Tx) error {
		if err := renumber(ctx, tx, workflowID, s.now()); err != nil {
			return err
		}
		var pos int
		if err := tx.QueryRowContext(ctx, `SELECT position FROM workflow_steps WHERE id = ? AND workflow_id = ?`, stepID, workflowID).Scan(&pos); err != nil {
			return err
		}
		target := pos + delta
		var otherID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM workflow_steps WHERE workflow_id = ? AND position = ?`, workflowID, target).Scan(&otherID)
		if err == sql.ErrNoRows {
			return nil // already at the edge
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET position = ? WHERE id = ?`, target, stepID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE workflow_steps SET position = ? WHERE id = ?`, pos, otherID)
		return err
	}))
}

func renumber(ctx context.Context, tx *sql.Tx, workflowID int64, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM workflow_steps WHERE workflow_id = ? ORDER BY position, id`, workflowID)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE workflow_steps SET position = ? WHERE id = ?`, i+1, id); err != nil {
			return err
		}
	}
	return touchWorkflow(ctx, tx, workflowID, now)
}

func touchWorkflow(ctx context.Context, tx *sql.Tx, id int64, now time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE workflows SET updated_at = ? WHERE id = ?`, now, id)
	return err
}

// CloneWorkflow copies a workflow with its steps and variables into the same
// project under an unused "<name> (copy)" name and returns the new ID. The
// copy gets a fresh webhook token with the webhook disabled; runs, ticket
// triggers and Forgejo hooks are not copied.
func (s *Store) CloneWorkflow(ctx context.Context, id int64) (int64, error) {
	var newID int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var projectID int64
		var name, desc string
		var costCap float64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, name, description, cost_cap_usd FROM workflows WHERE id = ?`, id).
			Scan(&projectID, &name, &desc, &costCap); err != nil {
			return err
		}
		name, err := copyName(name, 100, func(n string) (bool, error) {
			var c int
			err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflows WHERE project_id = ? AND name = ?`, projectID, n).Scan(&c)
			return c > 0, err
		})
		if err != nil {
			return err
		}
		now := s.now()
		res, err := tx.ExecContext(ctx, `INSERT INTO workflows
			(project_id, name, description, webhook_token, webhook_enabled, cost_cap_usd, created_at, updated_at)
			VALUES (?, ?, ?, ?, 0, ?, ?, ?)`, projectID, name, desc, NewWebhookToken(), costCap, now, now)
		if err != nil {
			return err
		}
		if newID, err = res.LastInsertId(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO workflow_steps
			(workflow_id, position, name, kind, agent_id, builtin, prompt_template, requires_approval, condition, repo_access, batch, sub_workflows,
			sandbox, command, allow_failure, created_at, updated_at)
			SELECT ?, position, name, kind, agent_id, builtin, prompt_template, requires_approval, condition, repo_access, batch, sub_workflows,
			sandbox, command, allow_failure, ?, ?
			FROM workflow_steps WHERE workflow_id = ? ORDER BY position, id`, newID, now, now, id); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO workflow_variables
			(workflow_id, position, name, default_value, description, choices, created_at, updated_at)
			SELECT ?, position, name, default_value, description, choices, ?, ?
			FROM workflow_variables WHERE workflow_id = ? ORDER BY position, id`, newID, now, now, id)
		return err
	})
	return newID, mapErr(err)
}

// WorkflowsWithStepKind lists the workflows (ID, project and name only)
// that have at least one step of a kind (issue #128: leftover test steps).
func (s *Store) WorkflowsWithStepKind(ctx context.Context, kind string) ([]Workflow, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT w.id, w.project_id, w.name FROM workflows w
		JOIN workflow_steps st ON st.workflow_id = w.id WHERE st.kind = ? ORDER BY w.id`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workflow
	for rows.Next() {
		var w Workflow
		if err := rows.Scan(&w.ID, &w.ProjectID, &w.Name); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
