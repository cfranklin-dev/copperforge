package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"copperforge/internal/profile"
)

// Run statuses.
const (
	RunQueued           = "queued"
	RunRunning          = "running"
	RunAwaitingApproval = "awaiting_approval"
	RunSucceeded        = "succeeded"
	RunFailed           = "failed"
	RunCanceled         = "canceled"
)

// Run step statuses.
const (
	StepPending          = "pending"
	StepAwaitingApproval = "awaiting_approval"
	StepRunning          = "running"
	StepSucceeded        = "succeeded"
	StepFailed           = "failed"
	StepSkipped          = "skipped"
	StepCanceled         = "canceled"
)

// ErrNoSteps is returned when starting a run of a workflow without steps.
var ErrNoSteps = errors.New("workflow has no steps")

// Run is one execution of a workflow.
type Run struct {
	ID           int64
	WorkflowID   int64
	WorkflowName string
	ProjectID    int64
	ProjectName  string
	Trigger      string
	Input        string
	Variables    map[string]string // workflow variable values resolved when the run was created
	RepoBase     string            // commit repository tools read from until the run branch exists
	Status       string
	Error        string
	InputTokens  int64 // uncached input (all input for runs before issue #49)
	OutputTokens int64
	// Prompt-cache usage (issue #49).
	CacheReadTokens  int64
	CacheWriteTokens int64
	CreatedAt        time.Time
	StartedAt        *time.Time
	FinishedAt       *time.Time

	// Where the run's output was committed (see package gitrepo).
	GitBranch  string
	GitCommit  string
	GitPushed  bool
	GitError   string
	GitSavedAt *time.Time

	CostCapUSD  float64 // the workflow's per-run spend cap when the run was created (issue #92); 0 = none
	TicketID    int64   // ticket that started the run (issue #36); 0 = none
	MergeCommit string  // commit made by the run's last merge step; "" = none

	// A sub-workflow run (issue #48) belongs to a workflows step of its
	// parent run; workers never claim it. 0 = a top-level run.
	ParentRunID  int64
	ParentStepID int64

	// A rerun (issue #94) copies the steps before RerunFrom (a position)
	// from run RerunOf and executes from there on. 0 = not a rerun.
	RerunOf   int64
	RerunFrom int
}

// IsCommit reports whether the run step is a commit step.
func (st RunStep) IsCommit() bool { return st.Kind == StepCommit }

// IsMerge reports whether the run step is a merge step.
func (st RunStep) IsMerge() bool { return st.Kind == StepMerge }

// NoModel reports whether the run step calls no model.
func (st RunStep) NoModel() bool { return noModelKind(st.Kind) }

// IsCloseTicket reports whether the run step is a close-ticket step.
func (st RunStep) IsCloseTicket() bool { return st.Kind == StepCloseTicket }

// IsWorkflows reports whether the run step runs sub-workflows (issue #48).
func (st RunStep) IsWorkflows() bool { return st.Kind == StepWorkflows }

// IsTest reports whether the step runs a project command (issue #97).
func (st RunStep) IsTest() bool { return st.Kind == StepTest }

// Passed is what later steps receive from the step through {{step}} and
// {{.Previous}} (issue #57): its final reply text, or the whole output for
// steps that recorded none.
func (st RunStep) Passed() string {
	if st.Result != "" {
		return st.Result
	}
	return st.Output
}

// Active reports whether the run may still change.
func (r Run) Active() bool {
	return r.Status == RunQueued || r.Status == RunRunning || r.Status == RunAwaitingApproval
}

// RunStep is a snapshot of a workflow step inside a run, with its result.
type RunStep struct {
	ID               int64
	RunID            int64
	Position         int
	Name             string
	AgentName        string
	Model            string
	Effort           string
	MaxTokens        int64
	SystemPrompt     string
	SkipBasePrompt   bool   // send SystemPrompt without the implicit base prompt (issue #44)
	BaseModules      string // base prompt modules (issue #53)
	PromptTemplate   string
	RequiresApproval bool
	Condition        string
	RepoAccess       string // repository tools: "", RepoRead or RepoWrite
	Kind             string // StepAgent, StepCommit, StepMerge, StepCloseTicket, StepWorkflows or StepTest
	Batch            bool   // run through the Message Batches API (issue #61)
	SubWorkflows     string // workflow IDs a workflows step runs (issue #48)
	NodeTools        bool   // agent step with dev node tools (issue #128; column sandbox, issue #97's sandbox tools before)
	Command          string // named command a test step runs (issue #97)
	AllowFailure     bool   // a failing test step still succeeds (issue #97)
	SkipReason       string // why the step was skipped by its condition
	Status           string
	Prompt           string
	Output           string // everything the step produced, tool activity included
	Result           string // what later steps receive (issue #57); "" = Output
	BatchID          string // the step's Message Batches API batch, while it runs
	StopReason       string
	ServedModel      string
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	Error            string
	// Actions are the one-sentence summaries the model wrote before each
	// action (issue #62), oldest first, one per line.
	Actions string
	// LastTool is the name of the tool the step called last (issue #160).
	LastTool string
	// PromptOverride, when set, is sent instead of the rendered template
	// (an edited prompt of a rerun, issue #94).
	PromptOverride string
	// Copied: the step's result was copied from the run this one reran
	// (issue #94); it was not executed here and used no tokens.
	Copied     bool
	ApprovedAt *time.Time
	StartedAt  *time.Time
	FinishedAt *time.Time
}

// LatestAction returns the most recent action summary, or "".
func (st RunStep) LatestAction() string {
	a := strings.TrimSpace(st.Actions)
	if i := strings.LastIndexByte(a, '\n'); i >= 0 {
		return a[i+1:]
	}
	return a
}

const runSelect = `SELECT r.id, r.workflow_id, w.name, w.project_id, p.name, r.trigger, r.input, r.status, r.error,
	r.input_tokens, r.output_tokens, r.cache_read_tokens, r.cache_write_tokens, r.created_at, r.started_at, r.finished_at,
	r.git_branch, r.git_commit, r.git_pushed, r.git_error, r.git_saved_at, r.variables, r.repo_base,
	COALESCE(r.ticket_id, 0), r.merge_commit, COALESCE(r.parent_run_id, 0), COALESCE(r.parent_step_id, 0), r.cost_cap_usd,
	COALESCE(r.rerun_of, 0), r.rerun_from
	FROM runs r JOIN workflows w ON w.id = r.workflow_id JOIN projects p ON p.id = w.project_id`

func scanRun(sc interface{ Scan(...any) error }) (Run, error) {
	var r Run
	var started, finished, saved sql.NullTime
	var vars string
	err := sc.Scan(&r.ID, &r.WorkflowID, &r.WorkflowName, &r.ProjectID, &r.ProjectName, &r.Trigger, &r.Input, &r.Status, &r.Error,
		&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.CreatedAt, &started, &finished,
		&r.GitBranch, &r.GitCommit, &r.GitPushed, &r.GitError, &saved, &vars, &r.RepoBase,
		&r.TicketID, &r.MergeCommit, &r.ParentRunID, &r.ParentStepID, &r.CostCapUSD,
		&r.RerunOf, &r.RerunFrom)
	r.StartedAt, r.FinishedAt, r.GitSavedAt = nullTime(started), nullTime(finished), nullTime(saved)
	if err == nil && vars != "" {
		if jerr := json.Unmarshal([]byte(vars), &r.Variables); jerr != nil {
			return r, jerr
		}
	}
	if r.Variables == nil {
		r.Variables = map[string]string{}
	}
	return r, err
}

// CreateRun snapshots the workflow's steps and agent settings into a new
// queued run, so later edits do not affect it. Variables take their defaults.
func (s *Store) CreateRun(ctx context.Context, workflowID int64, trigger, input string) (int64, error) {
	return s.CreateRunWithVars(ctx, workflowID, trigger, input, nil)
}

// CreateRunWithVars is CreateRun with variable values overriding the
// workflow's defaults. Invalid values return an error wrapping
// ErrInvalidVariable.
func (s *Store) CreateRunWithVars(ctx context.Context, workflowID int64, trigger, input string, vars map[string]string) (int64, error) {
	return s.createRun(ctx, workflowID, 0, trigger, input, vars, nil, "")
}

// CreateChildRun creates a sub-workflow run (issue #48) for the workflows
// step parentStepID of run parentRunID. The workflow must belong to the
// parent's project. The run starts as "running": the parent's worker runs it
// directly, so no worker ever claims it and the one-run-per-project rule
// does not hold it back. Variables take their defaults.
func (s *Store) CreateChildRun(ctx context.Context, workflowID, parentRunID, parentStepID int64, input string) (int64, error) {
	return s.createRun(ctx, workflowID, 0, "workflow", input, nil, &child{parentRunID, parentStepID}, "")
}

// child links a sub-workflow run to its parent.
type child struct{ runID, stepID int64 }

// CreateTicketRun is CreateRunWithVars for a run started by a ticket (issue
// #34) with trigger "ticket"; the run remembers the ticket for close-ticket
// steps (issue #36).
func (s *Store) CreateTicketRun(ctx context.Context, workflowID, ticketID int64, input string, vars map[string]string) (int64, error) {
	return s.createRun(ctx, workflowID, ticketID, "ticket", input, vars, nil, "")
}

// TriggerResolve is the trigger of a merge conflict resolver run (issue
// #102).
const TriggerResolve = "resolve"

// CreateResolveRun is CreateRunWithVars for a merge conflict resolver run
// (issue #102): trigger "resolve", and repository tools start from
// repoBase (the prepared merge commit) instead of the default branch. The
// base is set in the same transaction, so no worker can claim the run
// before it.
func (s *Store) CreateResolveRun(ctx context.Context, workflowID int64, input string, vars map[string]string, repoBase string) (int64, error) {
	return s.createRun(ctx, workflowID, 0, TriggerResolve, input, vars, nil, repoBase)
}

// TriggerDocs is the trigger of a documentation run (issue #105), queued
// after a merge into the default branch or by the Docs tab.
const TriggerDocs = "docs"

// QueueDocsRun queues a documentation run of workflowID whose repository
// tools start from repoBase (the default branch's tip; "" = the usual
// base). When the workflow already has a docs run waiting that has not
// started, no second run is created: that run is re-pinned to repoBase and
// input, and returned with created false, so a burst of merges costs one run.
func (s *Store) QueueDocsRun(ctx context.Context, workflowID int64, input, repoBase string) (id int64, created bool, err error) {
	err = s.db.W.QueryRowContext(ctx, `UPDATE runs SET repo_base = ?, input = ? WHERE id = (
			SELECT id FROM runs WHERE workflow_id = ? AND trigger = ? AND status = ? AND started_at IS NULL AND parent_run_id IS NULL
			ORDER BY id LIMIT 1)
		RETURNING id`, repoBase, input, workflowID, TriggerDocs, RunQueued).Scan(&id)
	switch {
	case err == nil:
		return id, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return 0, false, mapErr(err)
	}
	id, err = s.createRun(ctx, workflowID, 0, TriggerDocs, input, nil, nil, repoBase)
	return id, err == nil, err
}

func (s *Store) createRun(ctx context.Context, workflowID, ticketID int64, trigger, input string, vars map[string]string, parent *child, repoBase string) (int64, error) {
	var runID int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if err := workflowEnabled(ctx, tx, workflowID); err != nil {
			return err
		}
		if parent != nil {
			var same int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM workflows w JOIN workflows pw ON pw.project_id = w.project_id
				JOIN runs p ON p.workflow_id = pw.id WHERE w.id = ? AND p.id = ?`, workflowID, parent.runID).Scan(&same); err != nil {
				return err
			}
			if same == 0 {
				return ErrNotFound
			}
		}
		defs, err := listVariables(ctx, tx, workflowID)
		if err != nil {
			return err
		}
		resolved, err := ResolveVariables(defs, vars)
		if err != nil {
			return err
		}
		varsJSON, err := json.Marshal(resolved)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT s.position, s.name, COALESCE(a.name, ''), COALESCE(a.model, ''), COALESCE(a.effort, ''),
			COALESCE(a.max_tokens, 0), COALESCE(a.system_prompt, ''), COALESCE(a.skip_base_prompt, 0), COALESCE(a.base_modules, ''), s.prompt_template, s.requires_approval,
			s.condition, s.repo_access, s.kind, s.batch, s.sub_workflows, s.sandbox, s.command, s.allow_failure, s.builtin
			FROM workflow_steps s LEFT JOIN agents a ON a.id = s.agent_id
			WHERE s.workflow_id = ? ORDER BY s.position, s.id`, workflowID)
		if err != nil {
			return err
		}
		var steps []RunStep
		for rows.Next() {
			var st RunStep
			var builtin string
			if err := rows.Scan(&st.Position, &st.Name, &st.AgentName, &st.Model, &st.Effort, &st.MaxTokens, &st.SystemPrompt, &st.SkipBasePrompt, &st.BaseModules,
				&st.PromptTemplate, &st.RequiresApproval, &st.Condition, &st.RepoAccess, &st.Kind, &st.Batch, &st.SubWorkflows,
				&st.NodeTools, &st.Command, &st.AllowFailure, &builtin); err != nil {
				rows.Close()
				return err
			}
			// A built-in profile (issue #122) is snapshotted like an agent.
			if p, ok := profile.Lookup(builtin); ok && !st.NoModel() {
				st.AgentName, st.Model, st.Effort, st.MaxTokens = p.Name, p.Model, p.Effort, p.MaxTokens
				st.SystemPrompt, st.SkipBasePrompt, st.BaseModules = p.SystemPrompt, false, p.BaseModules
			}
			steps = append(steps, st)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(steps) == 0 {
			return ErrNoSteps
		}
		now := s.now()
		if runID, err = allocRunID(ctx, tx, now); err != nil {
			return err
		}
		status, started, parentRun, parentStep := RunQueued, any(nil), any(nil), any(nil)
		if parent != nil {
			status, started, parentRun, parentStep = RunRunning, now, parent.runID, parent.stepID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs (id, workflow_id, trigger, input, variables, status, created_at, started_at, ticket_id,
			parent_run_id, parent_step_id, cost_cap_usd, repo_base)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT cost_cap_usd FROM workflows WHERE id = ?), ?)`,
			runID, workflowID, trigger, input, string(varsJSON), status, now, started, nullID(ticketID), parentRun, parentStep, workflowID, repoBase); err != nil {
			return err
		}
		for i, st := range steps {
			if _, err := tx.ExecContext(ctx, `INSERT INTO run_steps
				(run_id, position, name, agent_name, model, effort, max_tokens, system_prompt, skip_base_prompt, base_modules, prompt_template,
				requires_approval, condition, repo_access, kind, batch, sub_workflows, sandbox, command, allow_failure, status)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				runID, i+1, st.Name, st.AgentName, st.Model, st.Effort, st.MaxTokens, st.SystemPrompt, boolInt(st.SkipBasePrompt),
				baseModules(st.BaseModules), st.PromptTemplate, boolInt(st.RequiresApproval), st.Condition, st.RepoAccess, st.Kind,
				boolInt(st.Batch), st.SubWorkflows, boolInt(st.NodeTools), st.Command, boolInt(st.AllowFailure), StepPending); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, ErrNoSteps) || errors.Is(err, ErrInvalidVariable) || errors.Is(err, ErrNotFound) || errors.Is(err, ErrWorkflowDisabled) {
		return 0, err
	}
	return runID, mapErr(err)
}

// workflowEnabled returns ErrWorkflowDisabled for a disabled workflow and
// ErrNotFound for a missing one (issue #122).
func workflowEnabled(ctx context.Context, tx *sql.Tx, workflowID int64) error {
	var disabled bool
	if err := tx.QueryRowContext(ctx, `SELECT disabled FROM workflows WHERE id = ?`, workflowID).Scan(&disabled); err != nil {
		return mapErr(err)
	}
	if disabled {
		return ErrWorkflowDisabled
	}
	return nil
}

// allocRunID issues the next run ID. Run IDs name git branches
// (agentflow/run-<id>), so they must never be reused after runs are deleted.
// runs.id is a plain INTEGER PRIMARY KEY (SQLite would hand out max(id)+1
// again), so the highest ID ever issued is kept in settings.
func allocRunID(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	var runID int64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(COALESCE((SELECT MAX(id) FROM runs), 0),
		COALESCE((SELECT CAST(value AS INTEGER) FROM settings WHERE key = 'run_id_seq'), 0)) + 1`).Scan(&runID); err != nil {
		return 0, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ('run_id_seq', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, runID, now)
	return runID, err
}

// ListChildRuns returns the sub-workflow runs a workflows step of a run
// started (issue #48), oldest first.
func (s *Store) ListChildRuns(ctx context.Context, parentRunID, parentStepID int64) ([]Run, error) {
	rows, err := s.db.R.QueryContext(ctx, runSelect+` WHERE r.parent_run_id = ? AND r.parent_step_id = ? ORDER BY r.id`, parentRunID, parentStepID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRun returns one run.
func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	r, err := scanRun(s.db.R.QueryRowContext(ctx, runSelect+` WHERE r.id = ?`, id))
	return r, mapErr(err)
}

// RunFilter narrows ListRuns.
type RunFilter struct {
	WorkflowID int64
	ProjectID  int64
	Status     string // "", a status, or "active"
	Limit      int
	Offset     int
}

// ListRuns returns runs, newest first.
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, error) {
	var where []string
	var args []any
	if f.WorkflowID > 0 {
		where = append(where, "r.workflow_id = ?")
		args = append(args, f.WorkflowID)
	}
	if f.ProjectID > 0 {
		where = append(where, "w.project_id = ?")
		args = append(args, f.ProjectID)
	}
	switch f.Status {
	case "":
	case "active":
		where = append(where, "r.status IN ('queued', 'running', 'awaiting_approval')")
	default:
		where = append(where, "r.status = ?")
		args = append(args, f.Status)
	}
	q := runSelect
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	q += " ORDER BY r.id DESC LIMIT ? OFFSET ?"
	args = append(args, f.Limit, f.Offset)
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const runStepCols = `id, run_id, position, name, agent_name, model, effort, max_tokens, system_prompt, skip_base_prompt, base_modules,
	prompt_template, requires_approval, condition, repo_access, kind, batch, sub_workflows, sandbox, command, allow_failure,
	skip_reason, status, prompt, output, result, batch_id,
	stop_reason, served_model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, error, actions,
	approved_at, started_at, finished_at, prompt_override, copied, last_tool`

func scanRunStep(sc interface{ Scan(...any) error }) (RunStep, error) {
	var st RunStep
	var approved, started, finished sql.NullTime
	err := sc.Scan(&st.ID, &st.RunID, &st.Position, &st.Name, &st.AgentName, &st.Model, &st.Effort, &st.MaxTokens,
		&st.SystemPrompt, &st.SkipBasePrompt, &st.BaseModules, &st.PromptTemplate, &st.RequiresApproval, &st.Condition, &st.RepoAccess, &st.Kind,
		&st.Batch, &st.SubWorkflows, &st.NodeTools, &st.Command, &st.AllowFailure, &st.SkipReason, &st.Status, &st.Prompt, &st.Output, &st.Result, &st.BatchID, &st.StopReason,
		&st.ServedModel, &st.InputTokens, &st.CacheReadTokens, &st.CacheWriteTokens, &st.OutputTokens, &st.Error, &st.Actions, &approved, &started, &finished,
		&st.PromptOverride, &st.Copied, &st.LastTool)
	st.ApprovedAt, st.StartedAt, st.FinishedAt = nullTime(approved), nullTime(started), nullTime(finished)
	return st, err
}

// RunStepStatus returns the status of step stepID of run runID, or
// ErrNotFound when the run has no such step. It reads one column, for
// handlers that only need to know a step still exists and succeeded
// (issue #85).
func (s *Store) RunStepStatus(ctx context.Context, runID, stepID int64) (string, error) {
	var status string
	err := s.db.R.QueryRowContext(ctx, `SELECT status FROM run_steps WHERE id = ? AND run_id = ?`, stepID, runID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return status, err
}

// GetRunStepOutput returns the status and output of step stepID of run
// runID, or ErrNotFound when the run has no such step: a single-row query
// for the preview and design site handlers, which need nothing else
// (issue #85).
func (s *Store) GetRunStepOutput(ctx context.Context, runID, stepID int64) (status, output string, err error) {
	err = s.db.R.QueryRowContext(ctx, `SELECT status, output FROM run_steps WHERE id = ? AND run_id = ?`, stepID, runID).Scan(&status, &output)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return status, output, err
}

// ListRunSteps returns a run's steps in order.
func (s *Store) ListRunSteps(ctx context.Context, runID int64) ([]RunStep, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+runStepCols+` FROM run_steps WHERE run_id = ? ORDER BY position`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunStep
	for rows.Next() {
		st, err := scanRunStep(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// ClaimNextRun atomically moves the oldest eligible queued run to running.
// A project resolves one run at a time (issue #21): a queued run is eligible
// only while no other run of its project is running or awaiting approval.
// Runs resuming after an approval go first, so a run that is half way through
// is not overtaken by an older run that was retried meanwhile. While a
// project's import is locked (issue #170), only its Import runs start.
func (s *Store) ClaimNextRun(ctx context.Context) (int64, bool, error) {
	var id int64
	err := s.db.W.QueryRowContext(ctx, `UPDATE runs SET status = ?, started_at = COALESCE(started_at, ?)
		WHERE id = (SELECT q.id FROM runs q JOIN workflows qw ON qw.id = q.workflow_id
			WHERE q.status = ? AND q.parent_run_id IS NULL
			AND NOT EXISTS (SELECT 1 FROM runs o JOIN workflows ow ON ow.id = o.workflow_id
				WHERE ow.project_id = qw.project_id AND o.id <> q.id AND o.status IN (?, ?))
			AND NOT EXISTS (SELECT 1 FROM projects pr WHERE pr.id = qw.project_id AND pr.analysis_status = ?)
			AND (q.trigger IN (?, ?) OR NOT EXISTS (SELECT 1 FROM project_imports pi WHERE pi.project_id = qw.project_id AND pi.locked = 1))
			ORDER BY EXISTS (SELECT 1 FROM run_steps rs WHERE rs.run_id = q.id AND rs.approved_at IS NOT NULL
				AND rs.status = ?) DESC, q.id
			LIMIT 1)
		RETURNING id`, RunRunning, s.now(), RunQueued, RunRunning, RunAwaitingApproval, AnalysisRunning, TriggerImport, TriggerReconcile, StepPending).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}

// BlockingRun returns the run of the same project that keeps a queued run
// waiting (one run per project at a time), or 0 when nothing blocks it.
func (s *Store) BlockingRun(ctx context.Context, runID int64) (int64, error) {
	var id int64
	err := s.db.R.QueryRowContext(ctx, `SELECT o.id FROM runs q JOIN workflows qw ON qw.id = q.workflow_id
		JOIN workflows ow ON ow.project_id = qw.project_id JOIN runs o ON o.workflow_id = ow.id
		WHERE q.id = ? AND q.status = ? AND o.id <> q.id AND o.status IN (?, ?)
		ORDER BY o.id LIMIT 1`, runID, RunQueued, RunRunning, RunAwaitingApproval).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// RequeueInterrupted returns runs left "running" by a crash or restart to the
// queue; their in-flight step restarts from scratch (a batch step resumes
// polling its saved batch). Interrupted sub-workflow runs (issue #48) are
// canceled instead: their parent's workflows step starts them again.
func (s *Store) RequeueInterrupted(ctx context.Context) (int64, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, finished_at = ?
			WHERE status IN (?, ?) AND run_id IN (SELECT id FROM runs WHERE status = ? AND parent_run_id IS NOT NULL)`,
			StepCanceled, now, StepPending, StepRunning, RunRunning); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = 'Interrupted by a restart', finished_at = ?
			WHERE status = ? AND parent_run_id IS NOT NULL`, RunCanceled, now, RunRunning); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, output = '', started_at = NULL, error = ''
			WHERE status = ? AND run_id IN (SELECT id FROM runs WHERE status = ?)`, StepPending, StepRunning, RunRunning); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE runs SET status = ? WHERE status = ?`, RunQueued, RunRunning)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// StartRunStep marks a step running with its rendered prompt. Uncommitted
// repository changes from an earlier attempt of the step (before a restart
// or retry) are discarded, so the step starts from a clean slate.
func (s *Store) StartRunStep(ctx context.Context, stepID int64, prompt string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM run_changes WHERE run_step_id = ? AND commit_hash = ''`, stepID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, prompt = ?, output = '', error = '', stop_reason = '',
			actions = '', last_tool = '', started_at = ?, finished_at = NULL WHERE id = ?`, StepRunning, prompt, s.now(), stepID)
		return err
	})
}

// SetRunStepBatch records the Message Batches API batch of a running step
// (issue #61), so a restart resumes polling it instead of paying twice.
func (s *Store) SetRunStepBatch(ctx context.Context, stepID int64, batchID string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_steps SET batch_id = ? WHERE id = ?`, batchID, stepID)
	return err
}

// SkipRunStep marks a step skipped because its condition was false.
func (s *Store) SkipRunStep(ctx context.Context, stepID int64, reason string) error {
	now := s.now()
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_steps SET status = ?, skip_reason = ?, prompt = '', output = '', error = '',
		started_at = ?, finished_at = ? WHERE id = ?`, StepSkipped, reason, now, now, stepID)
	return err
}

// maxActionsLen bounds the stored action summaries of one step; later
// summaries are dropped once it is reached.
const maxActionsLen = 32 << 10

// AddRunStepAction appends an action summary (issue #62) to a running step.
func (s *Store) AddRunStepAction(ctx context.Context, stepID int64, summary string) error {
	summary = strings.TrimSpace(strings.ReplaceAll(summary, "\n", " "))
	if summary == "" {
		return nil
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_steps
		SET actions = CASE WHEN actions = '' THEN ? ELSE actions || char(10) || ? END
		WHERE id = ? AND status = ? AND length(actions) < ?`, summary, summary, stepID, StepRunning, maxActionsLen)
	return err
}

// SetRunStepTool records the tool a running step is calling (issue #160).
func (s *Store) SetRunStepTool(ctx context.Context, stepID int64, tool string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_steps SET last_tool = ? WHERE id = ? AND status = ?`, tool, stepID, StepRunning)
	return err
}

// SaveRunStepOutput persists partial streamed output.
func (s *Store) SaveRunStepOutput(ctx context.Context, stepID int64, output string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE run_steps SET output = ? WHERE id = ? AND status = ?`, output, stepID, StepRunning)
	return err
}

// StepResult is the outcome of executing a step.
type StepResult struct {
	Status      string
	Output      string
	Result      string // what later steps receive (issue #57); "" = Output
	StopReason  string
	ServedModel string
	// Token usage (issue #49): InputTokens is uncached input only.
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	Error            string
}

// FinishRunStep records a step result and adds its token usage to the run.
func (s *Store) FinishRunStep(ctx context.Context, runID, stepID int64, res StepResult) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, output = ?, result = ?, stop_reason = ?, served_model = ?,
			input_tokens = ?, cache_read_tokens = ?, cache_write_tokens = ?, output_tokens = ?, error = ?, finished_at = ? WHERE id = ?`,
			res.Status, res.Output, res.Result, res.StopReason, res.ServedModel, res.InputTokens, res.CacheReadTokens, res.CacheWriteTokens,
			res.OutputTokens, res.Error, s.now(), stepID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE runs SET input_tokens = input_tokens + ?, cache_read_tokens = cache_read_tokens + ?,
			cache_write_tokens = cache_write_tokens + ?, output_tokens = output_tokens + ? WHERE id = ?`,
			res.InputTokens, res.CacheReadTokens, res.CacheWriteTokens, res.OutputTokens, runID)
		return err
	})
}

// FinishRun sets a terminal status. Steps not yet run are marked with
// pendingStatus (skipped or canceled).
func (s *Store) FinishRun(ctx context.Context, runID int64, status, errMsg, pendingStatus string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		now := s.now()
		if pendingStatus != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE run_steps SET status = ?, finished_at = ?
				WHERE run_id = ? AND status IN (?, ?, ?)`, pendingStatus, now, runID, StepPending, StepAwaitingApproval, StepRunning); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE runs SET status = ?, error = ?, finished_at = ? WHERE id = ?`, status, errMsg, now, runID)
		return err
	})
}

// RunStatus returns just the status of a run.
func (s *Store) RunStatus(ctx context.Context, runID int64) (string, error) {
	var st string
	err := s.db.R.QueryRowContext(ctx, `SELECT status FROM runs WHERE id = ?`, runID).Scan(&st)
	return st, mapErr(err)
}

// RunStats summarises runs for the dashboard.
type RunStats struct {
	Active, AwaitingApproval, Failed24h, Succeeded24h int
	InputTokens, OutputTokens                         int64
	CacheReadTokens, CacheWriteTokens                 int64 // issue #49
}

// TotalInput is all input tokens: uncached, cache reads and cache writes.
func (st RunStats) TotalInput() int64 {
	return st.InputTokens + st.CacheReadTokens + st.CacheWriteTokens
}

// TotalInput is all input tokens of a run: uncached, cache reads and writes.
func (r Run) TotalInput() int64 { return r.InputTokens + r.CacheReadTokens + r.CacheWriteTokens }

// TotalInput is all input tokens of a step: uncached, cache reads and writes.
func (st RunStep) TotalInput() int64 {
	return st.InputTokens + st.CacheReadTokens + st.CacheWriteTokens
}

// GetRunStats returns dashboard counters (failures and successes over the last 24h,
// token totals over the last 30 days).
func (s *Store) GetRunStats(ctx context.Context) (RunStats, error) {
	var st RunStats
	now := s.now()
	err := s.db.R.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(status IN ('queued', 'running')), 0),
		COALESCE(SUM(status = 'awaiting_approval'), 0),
		COALESCE(SUM(status = 'failed' AND created_at >= ?), 0),
		COALESCE(SUM(status = 'succeeded' AND created_at >= ?), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN input_tokens END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN output_tokens END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cache_read_tokens END), 0),
		COALESCE(SUM(CASE WHEN created_at >= ? THEN cache_write_tokens END), 0)
		FROM runs`, now.Add(-24*time.Hour), now.Add(-24*time.Hour), now.Add(-30*24*time.Hour), now.Add(-30*24*time.Hour),
		now.Add(-30*24*time.Hour), now.Add(-30*24*time.Hour)).
		Scan(&st.Active, &st.AwaitingApproval, &st.Failed24h, &st.Succeeded24h, &st.InputTokens, &st.OutputTokens,
			&st.CacheReadTokens, &st.CacheWriteTokens)
	return st, err
}

// CountQueuedRuns returns how many runs of a workflow are waiting to start.
func (s *Store) CountQueuedRuns(ctx context.Context, workflowID int64) (int, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM runs WHERE workflow_id = ? AND status = ?`, workflowID, RunQueued).Scan(&n)
	return n, err
}

// RunGit records where a run's output was committed.
type RunGit struct {
	Branch string
	Commit string
	Pushed bool
	Error  string
}

// SetRunGit stores the result of saving a run to the project repository.
func (s *Store) SetRunGit(ctx context.Context, runID int64, g RunGit) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE runs SET git_branch = ?, git_commit = ?, git_pushed = ?, git_error = ?, git_saved_at = ?
		WHERE id = ?`, g.Branch, g.Commit, boolInt(g.Pushed), g.Error, s.now(), runID)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetRunMergeCommit records the commit a run's merge step made (issue #36).
func (s *Store) SetRunMergeCommit(ctx context.Context, runID int64, commit string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE runs SET merge_commit = ? WHERE id = ?`, commit, runID)
	if err != nil {
		return err
	}
	return affected(res)
}
