// Package engine executes workflow runs in the background.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"copperforge/internal/forge"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/prompt"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// Options configures the engine.
type Options struct {
	Workers   int
	Catalog   func(ctx context.Context) []llm.Model // model capabilities
	Fallbacks func(ctx context.Context) bool        // server-side refusal fallbacks enabled
	// SaveInterval controls how often partial output is persisted.
	SaveInterval time.Duration
	// PollInterval is the fallback queue poll period.
	PollInterval time.Duration
	// Recorder, if set, is called after every run ends (to commit its output
	// to the project repository). Its failures must not affect the run.
	Recorder Recorder
	// Workspaces, if set, opens the project repository for steps with
	// repository access (issue #23).
	Workspaces Workspaces
	// Committer, if set, commits a run's pending repository changes for
	// commit steps (issue #19).
	Committer Committer
	// Merger, if set, merges a run's branch into the project's default
	// branch for merge steps (issue #35).
	Merger Merger
	// Tickets, if set, closes the ticket that started a run for
	// close-ticket steps (issue #36).
	Tickets Tickets
	// Forges, if set, gives steps with repository access read-only tools
	// for the project's issues and pull requests (issue #24).
	Forges Forges
	// ScheduleInterval is how often due workflow schedules are checked
	// (issue #90). 0 = 30 seconds.
	ScheduleInterval time.Duration
	// Now is the scheduler's clock. nil = time.Now.
	Now func() time.Time
	// Notifier, if set, is told when a top-level run starts waiting for
	// approval, fails or succeeds (issue #91).
	Notifier Notifier
	// DevNodes, if set, gives agent steps with dev node tools (issue #128)
	// read-only checks on the project's dev node and a dev redeploy.
	DevNodes DevNodes
	// StepTools, if set, offers agent steps with repository access more
	// tools: container template proposals (issue #143) and downloads
	// (issue #154).
	StepTools StepTools
}

// StepTools opens extra tools of an agent step with repository access
// (propose_container_template, download_file); nil = none for this step.
type StepTools interface {
	Open(ctx context.Context, run store.Run, st store.RunStep) ToolSession
}

// ToolSession is a step's set of extra tools.
type ToolSession = DevNodeSession

// DevNodes opens the dev node tools of agent steps (issue #128).
type DevNodes interface {
	// Open returns a session on the project's dev node for one step. When
	// the tools are unavailable (no dev node, deployments off, node not
	// connected) the session offers none and says why; the step runs.
	Open(ctx context.Context, run store.Run, st store.RunStep) DevNodeSession
}

// DevNodeSession is a step's dev node tools. When the tools are
// unavailable it offers none and its instructions say why.
type DevNodeSession interface {
	// Tools are the tool definitions (nil when unavailable).
	Tools() []llm.Tool
	// Instructions go at the end of the system prompt.
	Instructions() string
	// IsTool reports whether a call is one of its tools.
	IsTool(name string) bool
	// Run executes a dev node tool call.
	Run(ctx context.Context, call llm.ToolCall) llm.ToolResult
}

// ClosingSession is a tool session that holds something for its step (a
// test container, issue #165): the engine calls Close when the step ends.
type ClosingSession interface {
	Close()
}

// Notifier receives run events for outbound notifications (issue #91). It
// must return quickly (send in the background) and its failures never affect
// the run. Sub-workflow runs are not reported.
type Notifier interface {
	RunEvent(ctx context.Context, run store.Run, event string)
}

// Forges returns the forge client for a project's remote, or nil when the
// project has none on a supported forge.
type Forges interface {
	Forge(ctx context.Context, projectID int64) (*forge.Client, error)
}

// Committer commits a run's pending repository changes to its branch and
// returns a summary for the step output.
type Committer interface {
	CommitRun(ctx context.Context, runID int64, message string) (string, error)
}

// Merger merges a run's branch into its project's local default branch (it
// never pushes) and returns a summary for the step output.
type Merger interface {
	MergeRun(ctx context.Context, runID int64, message string) (string, error)
}

// Tickets closes a project's ticket with a note for a close-ticket step of
// run runID and returns a summary for the step output. It must refuse
// tickets of other projects. The note is shown to the ticket's submitter.
// Since issue #161 "closing" marks the ticket resolved and asks its
// submitter to confirm the fix.
type Tickets interface {
	CloseTicket(ctx context.Context, projectID, ticketID, runID int64, note string) (string, error)
}

// Workspaces opens the repository view a run step's tools work on.
type Workspaces interface {
	ForStep(ctx context.Context, run store.Run, stepID int64) (repotools.Workspace, error)
}

// stagedWrites tells a step's model what happens to its repository writes.
const stagedWrites = "Your writes are staged as pending changes of this run, visible to later steps; " +
	"a person reviews them and they are committed to the run's branch by a commit step."

// Recorder persists a finished run somewhere outside the database.
type Recorder interface {
	RecordRun(ctx context.Context, runID int64)
}

// Engine runs queued workflow runs with a bounded worker pool.
type Engine struct {
	store  *store.Store
	llm    llm.Client
	broker *Broker
	log    *slog.Logger
	opts   Options

	wake chan struct{}

	mu      sync.Mutex
	cancels map[int64]context.CancelFunc // in-flight runs
	wg      sync.WaitGroup
	bg      sync.WaitGroup // recordings started outside a worker
}

// New creates an engine. Call Start to begin processing.
func New(st *store.Store, client llm.Client, broker *Broker, log *slog.Logger, opts Options) *Engine {
	if opts.Workers < 1 {
		opts.Workers = 1
	}
	if opts.SaveInterval <= 0 {
		opts.SaveInterval = 2 * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 5 * time.Second
	}
	if opts.Catalog == nil {
		opts.Catalog = func(context.Context) []llm.Model { return llm.Catalog(nil) }
	}
	if opts.Fallbacks == nil {
		opts.Fallbacks = func(context.Context) bool { return true }
	}
	if opts.ScheduleInterval <= 0 {
		opts.ScheduleInterval = 30 * time.Second
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Engine{store: st, llm: client, broker: broker, log: log, opts: opts,
		wake: make(chan struct{}, 1), cancels: map[int64]context.CancelFunc{}}
}

// Broker returns the engine's event broker.
func (e *Engine) Broker() *Broker { return e.broker }

// Start resumes interrupted runs and launches the workers and the schedule
// ticker (issue #90). They stop when ctx is cancelled; Wait blocks until
// they have exited.
func (e *Engine) Start(ctx context.Context) error {
	n, err := e.store.RequeueInterrupted(ctx)
	if err != nil {
		return fmt.Errorf("requeue interrupted runs: %w", err)
	}
	if n > 0 {
		e.log.Info("resuming runs interrupted by a restart", "count", n)
	}
	for i := 0; i < e.opts.Workers; i++ {
		e.wg.Add(1)
		go e.worker(ctx, i)
	}
	e.wg.Add(1)
	go e.scheduler(ctx)
	e.Notify()
	return nil
}

// Wait blocks until all workers and background recordings have stopped.
func (e *Engine) Wait() {
	e.wg.Wait()
	e.bg.Wait()
}

// record saves a finished run with the configured recorder.
func (e *Engine) record(ctx context.Context, runID int64) {
	if e.opts.Recorder != nil {
		e.opts.Recorder.RecordRun(context.WithoutCancel(ctx), runID)
	}
}

// recordAsync records a run that was finished outside a worker (reject,
// cancel while paused) without blocking the HTTP request.
func (e *Engine) recordAsync(runID int64) {
	if e.opts.Recorder == nil {
		return
	}
	e.bg.Add(1)
	go func() {
		defer e.bg.Done()
		e.record(context.Background(), runID)
		e.broker.Publish(runID, Event{Type: EventStatus})
	}()
}

// Notify wakes a worker to check the queue (call after enqueuing a run).
func (e *Engine) Notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) worker(ctx context.Context, n int) {
	defer e.wg.Done()
	t := time.NewTicker(e.opts.PollInterval)
	defer t.Stop()
	for {
		for {
			if ctx.Err() != nil {
				return
			}
			id, ok, err := e.store.ClaimNextRun(ctx)
			if err != nil {
				if ctx.Err() == nil {
					e.log.Error("claim run", "err", err)
				}
				break
			}
			if !ok {
				break
			}
			e.Notify() // let another idle worker look for more work
			e.execute(ctx, id)
		}
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-t.C:
		}
	}
}

// Cancel stops an in-flight run (aborting its API request) or marks a queued
// or paused run canceled. It reports whether anything was canceled.
func (e *Engine) Cancel(ctx context.Context, runID int64) (bool, error) {
	e.mu.Lock()
	cancel, running := e.cancels[runID]
	e.mu.Unlock()
	if running {
		cancel() // execute() records the cancellation
		return true, nil
	}
	status, err := e.store.RunStatus(ctx, runID)
	if err != nil {
		return false, err
	}
	if status == store.RunRunning {
		// A worker claimed the run but has not registered it yet; wait briefly.
		for i := 0; i < 40; i++ {
			time.Sleep(25 * time.Millisecond)
			e.mu.Lock()
			cancel, running = e.cancels[runID]
			e.mu.Unlock()
			if running {
				cancel()
				return true, nil
			}
		}
		return false, nil
	}
	if status != store.RunQueued && status != store.RunAwaitingApproval {
		return false, nil
	}
	if err := e.store.FinishRun(ctx, runID, store.RunCanceled, "Canceled by user", store.StepCanceled); err != nil {
		return false, err
	}
	_ = e.store.AddEvent(ctx, runID, "warn", "run.canceled", fmt.Sprintf("Run #%d canceled", runID))
	e.broker.Publish(runID, Event{Type: EventStatus})
	e.broker.Publish(runID, Event{Type: EventDone})
	if status == store.RunAwaitingApproval {
		e.recordAsync(runID) // earlier steps may have produced output
		e.Notify()           // the project may have queued runs waiting for this one
	}
	return true, nil
}

// errCanceledByUser distinguishes a user cancel from shutdown.
var errCanceledByUser = errors.New("canceled by user")

func (e *Engine) execute(parent context.Context, runID int64) {
	ctx, cancel := context.WithCancelCause(parent)
	e.mu.Lock()
	e.cancels[runID] = func() { cancel(errCanceledByUser) }
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.cancels, runID)
		e.mu.Unlock()
		cancel(nil)
	}()

	log := e.log.With("run", runID)
	run, err := e.store.GetRun(ctx, runID)
	if err != nil {
		log.Error("load run", "err", err)
		return
	}
	e.broker.Publish(runID, Event{Type: EventStatus})

	outcome := e.runSteps(ctx, log, run)
	if parent.Err() != nil {
		// Shutting down: leave the run "running" so the next start requeues it.
		log.Info("run interrupted by shutdown; it will resume on restart")
		return
	}
	e.finish(ctx, run, outcome)
}

// finish records a run's outcome, saves it to the repository and tells the
// live view.
func (e *Engine) finish(ctx context.Context, run store.Run, outcome outcome) {
	runID := run.ID
	bg := context.WithoutCancel(ctx)
	switch outcome.status {
	case store.RunAwaitingApproval:
		// Paused; state already recorded.
	case store.RunSucceeded:
		_ = e.store.FinishRun(bg, runID, store.RunSucceeded, "", "")
		_ = e.store.AddEvent(bg, runID, "info", "run.succeeded", fmt.Sprintf("Run #%d of %s succeeded", runID, run.WorkflowName))
		e.notifyRun(bg, run, "run.succeeded")
	case store.RunCanceled:
		_ = e.store.FinishRun(bg, runID, store.RunCanceled, "Canceled by user", store.StepCanceled)
		_ = e.store.AddEvent(bg, runID, "warn", "run.canceled", fmt.Sprintf("Run #%d canceled", runID))
	default:
		_ = e.store.FinishRun(bg, runID, store.RunFailed, outcome.err, store.StepSkipped)
		_ = e.store.AddEvent(bg, runID, "error", "run.failed", fmt.Sprintf("Run #%d of %s failed: %s", runID, run.WorkflowName, outcome.err))
		e.notifyRun(bg, run, "run.failed")
	}
	if outcome.status != store.RunAwaitingApproval {
		e.record(bg, runID)
	}
	e.broker.Publish(runID, Event{Type: EventStatus})
	if outcome.status != store.RunAwaitingApproval {
		e.broker.Publish(runID, Event{Type: EventDone})
	}
}

type outcome struct {
	status string
	err    string
}

func (e *Engine) runSteps(ctx context.Context, log *slog.Logger, run store.Run) outcome {
	steps, err := e.store.ListRunSteps(ctx, run.ID)
	if err != nil {
		return outcome{store.RunFailed, "load steps: " + err.Error()}
	}
	project, err := e.store.GetProject(ctx, run.ProjectID)
	if err != nil {
		return outcome{store.RunFailed, "load project: " + err.Error()}
	}

	data := prompt.Data{
		Input: run.Input,
		Project: prompt.Project{Name: project.Name, RepoURL: project.RepoURL, DefaultBranch: project.DefaultBranch,
			Description: project.Description, Context: project.Context, Deployment: e.store.DeploymentNote(ctx, project.ID),
			TechPrefs: e.store.TechPrefsNote(ctx, project.ID), // issue #184
			MadeIn:    !project.NoMadeIn},                     // issue #189
		Steps: map[string]string{},
		Vars:  run.Variables,
	}
	if data.Vars == nil {
		data.Vars = map[string]string{}
	}
	kind, verb := "run.started", "started"
	for _, st := range steps {
		if st.Status != store.StepPending && !st.Copied {
			kind, verb = "run.resumed", "resumed"
			break
		}
	}
	_ = e.store.AddEvent(ctx, run.ID, "info", kind, fmt.Sprintf("Run #%d of %s %s", run.ID, run.WorkflowName, verb))

	data.Workflow.Name = run.WorkflowName
	data.Run.ID = run.ID
	data.Run.Trigger = run.Trigger
	data.Run.TicketID = run.TicketID
	data.Run.MergeCommit = run.MergeCommit

	for _, st := range steps {
		switch st.Status {
		case store.StepSucceeded:
			data.Steps[st.Name] = st.Passed()
			data.Previous = st.Passed()
			continue
		case store.StepSkipped, store.StepCanceled:
			if st.SkipReason != "" {
				data.Steps[st.Name] = "" // skipped by its condition; later steps may still reference it
			}
			continue
		}
		runIt, err := e.checkCondition(ctx, run, st, data)
		if err != nil {
			return outcome{store.RunFailed, fmt.Sprintf("step %q: %s", st.Name, err)}
		}
		if !runIt {
			data.Steps[st.Name] = ""
			continue
		}
		if paused, out := e.approvalGate(ctx, run, st); paused {
			return out
		}
		var res stepOutcome
		switch {
		case st.IsCommit():
			res = e.runCommit(ctx, log, run, st, data)
		case st.IsMerge():
			res = e.runMerge(ctx, log, run, st, data)
		case st.IsCloseTicket():
			res = e.runCloseTicket(ctx, log, run, st, data)
		case st.IsWorkflows():
			res = e.runWorkflows(ctx, log, run, st, data)
		case st.IsTest():
			// Sandboxes were removed (issue #128); a run snapshotted before
			// that fails here rather than passing untested.
			res = stepOutcome{status: store.StepFailed, err: "test steps were removed from Copperforge (issue #128); remove this step from the workflow"}
			_ = e.store.FinishRunStep(context.WithoutCancel(ctx), run.ID, st.ID, store.StepResult{Status: store.StepFailed, Error: res.err})
		default:
			res = e.runStep(ctx, log, run, st, data)
		}
		if res.status != store.StepSucceeded {
			if context.Cause(ctx) == errCanceledByUser {
				return outcome{store.RunCanceled, ""}
			}
			return outcome{store.RunFailed, fmt.Sprintf("step %q: %s", st.Name, res.err)}
		}
		passed := res.output
		if res.passed != "" {
			passed = res.passed
		}
		data.Steps[st.Name] = passed
		data.Previous = passed
		if st.IsMerge() {
			if r, err := e.store.GetRun(context.WithoutCancel(ctx), run.ID); err == nil {
				data.Run.MergeCommit = r.MergeCommit
			}
		}
	}
	return outcome{status: store.RunSucceeded}
}

// checkCondition evaluates a step's condition. A false condition marks the
// step skipped; an invalid one fails the step.
func (e *Engine) checkCondition(ctx context.Context, run store.Run, st store.RunStep, data prompt.Data) (bool, error) {
	if strings.TrimSpace(st.Condition) == "" {
		return true, nil
	}
	ok, err := prompt.Condition(st.Condition, data)
	bg := context.WithoutCancel(ctx)
	if err != nil {
		msg := "condition: " + err.Error()
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepFailed, Error: msg})
		return false, errors.New(msg)
	}
	if ok {
		return true, nil
	}
	reason := "condition was false: " + st.Condition
	if err := e.store.SkipRunStep(bg, st.ID, reason); err != nil {
		return false, fmt.Errorf("skip step: %w", err)
	}
	_ = e.store.AddEvent(bg, run.ID, "info", "step.skipped",
		fmt.Sprintf("Run #%d skipped step %q (%s)", run.ID, st.Name, reason))
	e.broker.Publish(run.ID, Event{Type: EventStatus})
	return false, nil
}

// approvalGate pauses the run before a step that needs human approval and
// has not been approved yet.
func (e *Engine) approvalGate(ctx context.Context, run store.Run, st store.RunStep) (bool, outcome) {
	if !st.RequiresApproval || st.ApprovedAt != nil {
		return false, outcome{}
	}
	if err := e.store.PauseForApproval(ctx, run.ID, st.ID); err != nil {
		return true, outcome{store.RunFailed, "pause for approval: " + err.Error()}
	}
	_ = e.store.AddEvent(ctx, run.ID, "warn", "run.awaiting_approval",
		fmt.Sprintf("Run #%d of %s is waiting for approval before step %q", run.ID, run.WorkflowName, st.Name))
	e.notifyRun(ctx, run, "run.awaiting_approval")
	return true, outcome{status: store.RunAwaitingApproval}
}

// notifyRun reports a run event to the notifier, except for sub-workflow
// runs, whose parent is reported instead.
func (e *Engine) notifyRun(ctx context.Context, run store.Run, event string) {
	if e.opts.Notifier != nil && run.ParentRunID == 0 {
		e.opts.Notifier.RunEvent(context.WithoutCancel(ctx), run, event)
	}
}

// Approve lets a paused run continue with its waiting step.
func (e *Engine) Approve(ctx context.Context, runID int64) error {
	name, err := e.store.ApproveStep(ctx, runID)
	if err != nil {
		return err
	}
	_ = e.store.AddEvent(ctx, runID, "info", "run.approved", fmt.Sprintf("Step %q of run #%d approved", name, runID))
	e.broker.Publish(runID, Event{Type: EventStatus})
	e.Notify()
	return nil
}

// Reject ends a paused run with the reviewer's reason.
func (e *Engine) Reject(ctx context.Context, runID int64, reason string) error {
	name, err := e.store.RejectStep(ctx, runID, reason)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("Step %q of run #%d rejected", name, runID)
	if reason != "" {
		msg += ": " + reason
	}
	_ = e.store.AddEvent(ctx, runID, "warn", "run.rejected", msg)
	e.broker.Publish(runID, Event{Type: EventStatus})
	e.broker.Publish(runID, Event{Type: EventDone})
	e.recordAsync(runID)
	e.Notify() // the project may have queued runs waiting for this one
	return nil
}

// Retry re-queues a failed or canceled run from its first unfinished step.
func (e *Engine) Retry(ctx context.Context, runID int64) error {
	if err := e.store.RetryRun(ctx, runID); err != nil {
		return err
	}
	_ = e.store.AddEvent(ctx, runID, "info", "run.retried", fmt.Sprintf("Run #%d retried", runID))
	e.Notify()
	return nil
}

// StepRequest builds the model request for an agent step whose prompt
// rendered to rendered: the agent's settings, the system prompt (base prompt
// unless the agent opted out, project context) and, for steps with
// repository access, the repository tools, the forge tools when fc is not
// nil and the dev node tools when the step has them and dn is not nil
// (issue #128), the extra step tools when tp is not nil (issues #143,
// #154), plus the ticket image tool when ticketImages > 0 (issue #99).
// RunTool is left for the caller. The token estimate (issue #45) uses
// it too, so estimates count what runs send.
func StepRequest(st store.RunStep, model llm.Model, rendered string, project prompt.Project, fc *forge.Client, dn, tp ToolSession, fallbacks bool, ticketImages int) llm.Request {
	req := llm.Request{
		Model:  model,
		System: prompt.WithProjectContext(prompt.SystemFor(st.BaseModules, st.SystemPrompt, st.SkipBasePrompt), project, rendered),
		// The static base prompt is cached on its own, so every agent with
		// the same modules shares it (issue #51); the agent prompt and
		// project context follow in a second cached block.
		SystemPrefix: prompt.CachePrefix(st.BaseModules, st.SkipBasePrompt),
		Prompt:       rendered,
		Effort:       st.Effort,
		MaxTokens:    st.MaxTokens,
		Fallbacks:    fallbacks,
	}
	if ticketImages > 0 {
		req.System += ticketImageInstructions(ticketImages)
		req.Tools = append(req.Tools, ticketImageTool(ticketImages))
	}
	if st.RepoAccess == "" {
		req.Batch = st.Batch && len(req.Tools) == 0 // issue #61: only single-turn steps can batch
		return req
	}
	write := st.RepoAccess == store.RepoWrite
	req.System += repotools.Instructions(write, stagedWrites)
	req.Tools = append(req.Tools, repotools.Tools(write)...)
	// Long tool loops: clear old tool results once the context grows
	// (issue #58) and give the model a budget to pace itself (issue #59).
	req.ClearToolUses = true
	req.TaskBudget = ToolTaskBudget
	if p, ok := profile.Lookup(profile.Build); ok && st.AgentName == p.Name {
		// The app builder writes a whole first version (issue #182). Runs
		// snapshot only the name; agent names are unique.
		req.MaxToolTurns = LongMaxToolTurns
	}
	if fc != nil {
		req.System += forge.Instructions(fc)
		req.Tools = append(req.Tools, forge.Tools()...)
	}
	if st.NodeTools && dn != nil {
		req.System += dn.Instructions()
		if tools := dn.Tools(); len(tools) > 0 {
			req.Tools = append(req.Tools, tools...)
			// Deploy, check, fix cycles take more turns than reading and writing.
			req.MaxToolTurns = LongMaxToolTurns
		}
	}
	if tp != nil {
		req.System += tp.Instructions()
		req.Tools = append(req.Tools, tp.Tools()...)
	}
	return req
}

// LongMaxToolTurns bounds the requests of a step with dev node tools (issue
// #128) and of the app builder (issue #182); other tool steps get
// llm.DefaultMaxToolTurns.
const LongMaxToolTurns = 120

// requestLimitAdvice ends the error of a step that ran out of requests.
const requestLimitAdvice = ". Retry runs the step again and keeps its uncommitted changes; if it stops here again, give it a smaller task or split the work over several steps"

// ToolTaskBudget is the task budget of a tool-using step (issue #59): the
// tokens the model may generate and read in tool results over the whole
// loop, so it paces itself instead of being cut off.
const ToolTaskBudget = 200_000

type stepOutcome struct {
	status string
	output string
	passed string // what later steps receive when it differs from output (issue #57)
	err    string
}

func (e *Engine) runStep(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep, data prompt.Data) stepOutcome {
	bg := context.WithoutCancel(ctx) // record results even if the run is being canceled
	fail := func(status, msg, output string, res llm.Result) stepOutcome {
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{
			Status: status, Output: output, Error: msg, StopReason: res.StopReason,
			ServedModel: res.ServedModel, InputTokens: res.InputTokens, OutputTokens: res.OutputTokens,
			CacheReadTokens: res.CacheReadTokens, CacheWriteTokens: res.CacheWriteTokens,
		})
		return stepOutcome{status: status, err: msg}
	}

	rendered := st.PromptOverride // an edited prompt of a rerun (issue #94)
	if rendered == "" {
		var err error
		if rendered, err = prompt.Render(st.PromptTemplate, data); err != nil {
			return fail(store.StepFailed, "prompt template: "+err.Error(), "", llm.Result{})
		}
	}
	// What the model gets: the rendered prompt, plus the files an earlier
	// attempt staged. The note is not stored with the step, because a rerun
	// can reuse the stored prompt and does not have those files.
	sent := rendered + e.earlierAttempt(ctx, log, run, st)
	model := llm.Lookup(e.opts.Catalog(ctx), st.Model)
	fallbacks := e.opts.Fallbacks(ctx)
	// Where the wait before a step's first output goes (issue #156).
	var timing stepTiming
	begin := time.Now()

	// Dev node tools (issue #128): opened per step from the live settings.
	var dn DevNodeSession
	if st.NodeTools && st.RepoAccess != "" && e.opts.DevNodes != nil {
		dn = e.opts.DevNodes.Open(ctx, run, st)
		if c, ok := dn.(ClosingSession); ok {
			defer c.Close()
		}
	}
	// Container template proposals (issue #143) and downloads (issue #154).
	var tp ToolSession
	if st.RepoAccess != "" && e.opts.StepTools != nil {
		tp = e.opts.StepTools.Open(ctx, run, st)
	}

	ticketID, images := e.ticketImages(ctx, run)

	// Spend caps (issue #92): refuse to start a step whose estimate would
	// break a cap; the tool loop below stops between turns once one is hit.
	spend, err := e.loadBudget(ctx, run)
	if err != nil {
		log.Warn("budget: load caps", "err", err)
	}
	timing.setup = time.Since(begin)
	if spend.active() {
		t0 := time.Now()
		est := e.estimateStep(ctx, st, model, sent, data.Project, dn, tp, fallbacks, images)
		timing.count = time.Since(t0)
		if msg := spend.exceeded(est, true); msg != "" {
			_ = e.store.AddEvent(bg, run.ID, "warn", "run.budget", fmt.Sprintf("Run #%d stopped before step %q: %s", run.ID, st.Name, msg))
			return fail(store.StepFailed, msg, "", llm.Result{})
		}
	}
	if err := e.store.StartRunStep(ctx, st.ID, rendered); err != nil {
		return stepOutcome{status: store.StepFailed, err: "start step: " + err.Error()}
	}
	e.broker.startStep(run.ID, st.ID)
	defer e.broker.endStep(run.ID)
	e.broker.Publish(run.ID, Event{Type: EventStatus})
	log.Info("step started", "step", st.Name, "model", st.Model, "effort", st.Effort)

	// Partial output is persisted periodically, off the stream path, so a
	// page reload shows progress (issue #82); the broker has the live text.
	saver := newStepSaver(e.opts.SaveInterval,
		func(output string) {
			if err := e.store.SaveRunStepOutput(bg, st.ID, output); err != nil {
				log.Warn("save partial output", "err", err)
			}
		},
		func(summary string) {
			if err := e.store.AddRunStepAction(bg, st.ID, summary); err != nil {
				log.Warn("save action summary", "err", err)
			}
		})
	// Each action summary also goes live to the run page (issue #158), and
	// a long stretch of text after the last one shows as "Writing reply…".
	var sinceAction atomic.Int64 // text streamed since the last summary
	record := func(summary string) {
		sinceAction.Store(0)
		saver.action(summary)
		e.broker.Publish(run.ID, Event{Type: EventAction, StepID: st.ID, Text: summary})
	}
	// mu guards the action scanner and announced.
	var mu sync.Mutex
	// Action summaries (issue #62): the base prompt asks the model for an
	// "[action] ..." line before each action; each one is stored as the
	// step's latest status. A tool call made without one records the tool's
	// own summary instead, so agents without the base prompt still report.
	announced := false
	actions := prompt.ActionScanner{On: func(summary string) {
		announced = true
		record(summary)
	}}
	onDelta := func(text string) {
		e.broker.appendDelta(run.ID, st.ID, text)
		saver.append(text)
		mu.Lock()
		actions.Write(text)
		mu.Unlock()
		n := int64(len(text))
		if after := sinceAction.Add(n); after > writingAfter && after-n <= writingAfter {
			e.broker.Publish(run.ID, Event{Type: EventAction, StepID: st.ID, Text: WritingActivity})
		}
	}

	req := StepRequest(st, model, sent, data.Project, nil, dn, tp, fallbacks, images)
	if st.RepoAccess != "" {
		if e.opts.Workspaces == nil {
			return fail(store.StepFailed, "repository tools are not available", "", llm.Result{})
		}
		t0 := time.Now()
		ws, err := e.opts.Workspaces.ForStep(ctx, run, st.ID)
		timing.workspace = time.Since(t0)
		if err != nil {
			if ctx.Err() != nil && context.Cause(ctx) != errCanceledByUser {
				return stepOutcome{status: store.StepFailed, err: "interrupted"}
			}
			return fail(store.StepFailed, "open the project repository: "+err.Error(), "", llm.Result{})
		}
		write := st.RepoAccess == store.RepoWrite
		fc := e.forge(ctx, log, run.ProjectID)
		req = StepRequest(st, model, sent, data.Project, fc, dn, tp, fallbacks, images)
		// Progress notes between tool calls (models with ProgressUpdates)
		// carry the "[action]" line, or are a summary in themselves.
		req.OnProgress = func(text string) {
			summary := ""
			for _, line := range strings.Split(text, "\n") {
				if s, ok := prompt.ParseAction(line); ok {
					summary = s
				}
			}
			if summary == "" {
				summary = prompt.Truncate(strings.Join(strings.Fields(text), " "), prompt.MaxActionLen)
			}
			mu.Lock()
			announced = true
			mu.Unlock()
			record(summary)
		}
		req.RunTool = func(ctx context.Context, call llm.ToolCall) llm.ToolResult {
			mu.Lock()
			actions.Flush()
			said := announced
			announced = false
			mu.Unlock()
			var out llm.ToolResult
			if fc != nil && forge.IsTool(call.Name) {
				out = forge.Run(ctx, fc, call)
			} else if dn != nil && dn.IsTool(call.Name) {
				out = dn.Run(ctx, call)
			} else if tp != nil && tp.IsTool(call.Name) {
				out = tp.Run(ctx, call)
			} else {
				out = repotools.Run(ctx, ws, write, call)
			}
			if !said && out.Summary != "" {
				record(prompt.Truncate(out.Summary, prompt.MaxActionLen))
			}
			return out
		}
	}
	if images > 0 {
		inner := req.RunTool
		req.RunTool = func(ctx context.Context, call llm.ToolCall) llm.ToolResult {
			if call.Name != TicketImageTool {
				if inner == nil {
					return llm.ToolResult{Content: "unknown tool " + call.Name, IsError: true}
				}
				return inner(ctx, call)
			}
			out := e.viewTicketImage(ctx, ticketID, call)
			if out.Summary != "" {
				record(out.Summary)
			}
			return out
		}
	}
	if req.RunTool != nil {
		// The tool name is the ticket pages' phase ("Reading the code",
		// issue #160); tool calls are not on the stream path.
		inner := req.RunTool
		req.RunTool = func(ctx context.Context, call llm.ToolCall) llm.ToolResult {
			if err := e.store.SetRunStepTool(bg, st.ID, call.Name); err != nil {
				log.Warn("save tool name", "err", err)
			}
			return inner(ctx, call)
		}
	}
	if spend.active() {
		req.Continue = func(sofar llm.Result) error {
			if msg := spend.exceeded(resultCost(st, sofar), false); msg != "" {
				return &BudgetError{Msg: msg}
			}
			return nil
		}
	}
	if req.Batch {
		req.BatchID = st.BatchID
		req.OnBatch = func(id string) {
			if err := e.store.SetRunStepBatch(bg, st.ID, id); err != nil {
				log.Warn("save batch id", "err", err)
			}
			log.Info("step submitted as a batch", "step", st.Name, "batch", id)
		}
		// A shutdown keeps the batch for the restart; a user cancel stops it.
		req.KeepBatch = func() bool { return context.Cause(ctx) != errCanceledByUser }
	}
	// Thinking and tool input stream no text (issue #156): say what is
	// going on, live only, unless the model has just announced its action.
	req.OnBlockStart = func(kind llm.BlockKind, tool string) {
		text := ThinkingActivity
		if kind == llm.BlockToolUse {
			mu.Lock()
			actions.Flush()
			said := announced
			mu.Unlock()
			if said {
				return
			}
			text = fmt.Sprintf(ToolActivity, tool)
		}
		sinceAction.Store(0)
		e.broker.Publish(run.ID, Event{Type: EventAction, StepID: st.ID, Text: text})
	}
	saver.start()
	timing.request = time.Since(begin)
	res, err := e.llm.Generate(ctx, req, onDelta)
	timing.log(log, st.Name, res.Timing)

	mu.Lock()
	actions.Flush()
	mu.Unlock()
	saver.close() // writes the queued action summaries before the step finishes
	partial := saver.output()
	if res.Text == "" {
		res.Text = partial
	}

	if err != nil {
		if context.Cause(ctx) == errCanceledByUser {
			return fail(store.StepCanceled, "canceled by user", res.Text, res)
		}
		if ctx.Err() != nil {
			// Shutdown: leave the step running; it restarts after the restart.
			return stepOutcome{status: store.StepFailed, err: "interrupted"}
		}
		msg := llm.Describe(err)
		var be *BudgetError
		if errors.As(err, &be) {
			msg = be.Msg
			_ = e.store.AddEvent(bg, run.ID, "warn", "run.budget", fmt.Sprintf("Run #%d stopped during step %q: %s", run.ID, st.Name, msg))
		}
		if errors.Is(err, llm.ErrToolTurns) {
			// Never a success: later steps would commit or merge unfinished work.
			msg += requestLimitAdvice
		}
		log.Warn("step failed", "step", st.Name, "err", msg)
		return fail(store.StepFailed, msg, res.Text, res)
	}

	switch res.StopReason {
	case "refusal":
		msg := "Claude declined this request (safety refusal"
		if res.RefusalCategory != "" {
			msg += ", category " + res.RefusalCategory
		}
		msg += ")"
		if res.RefusalExplanation != "" {
			msg += ": " + res.RefusalExplanation
		}
		return fail(store.StepFailed, msg, res.Text, res)
	case "max_tokens":
		return fail(store.StepFailed, fmt.Sprintf("output was cut off at the agent's max output tokens (%d); raise it on the agent and retry", st.MaxTokens), res.Text, res)
	case "model_context_window_exceeded":
		return fail(store.StepFailed, "the prompt exceeded the model's context window; shorten the inputs", res.Text, res)
	}
	if res.Unfinished != "" {
		// Later steps would commit or merge half the work (issue #182).
		msg := "the agent ran short of model requests and left work unfinished: " + prompt.Truncate(res.Unfinished, prompt.MaxActionLen) + requestLimitAdvice
		log.Warn("step failed", "step", st.Name, "err", msg)
		return fail(store.StepFailed, msg, res.Text, res)
	}
	if strings.TrimSpace(res.Text) == "" {
		return fail(store.StepFailed, "the model returned no text (stop reason "+res.StopReason+")", "", res)
	}

	passed := e.passedResult(bg, run, st, res)
	if err := e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{
		Status: store.StepSucceeded, Output: res.Text, Result: passed, StopReason: res.StopReason, ServedModel: res.ServedModel,
		InputTokens: res.InputTokens, OutputTokens: res.OutputTokens,
		CacheReadTokens: res.CacheReadTokens, CacheWriteTokens: res.CacheWriteTokens,
	}); err != nil {
		return stepOutcome{status: store.StepFailed, err: "save result: " + err.Error()}
	}
	log.Info("step succeeded", "step", st.Name, "input_tokens", res.InputTokens, "cache_read_tokens", res.CacheReadTokens,
		"cache_write_tokens", res.CacheWriteTokens, "output_tokens", res.OutputTokens)
	return stepOutcome{status: store.StepSucceeded, output: res.Text, passed: passed}
}

// passedResult is what later steps receive from an agent step (issue #57):
// the final turn's text without the tool activity of earlier turns, plus the
// list of files the step staged, which later steps with repository access can
// read. It is "" (meaning the whole output) for steps without tool calls.
func (e *Engine) passedResult(ctx context.Context, run store.Run, st store.RunStep, res llm.Result) string {
	if res.ToolCalls == 0 {
		// Action summaries (issue #62) stay in the output but are not
		// passed on.
		if stripped := prompt.StripActions(res.Text); stripped != res.Text {
			return stripped
		}
		return ""
	}
	out := strings.TrimSpace(prompt.StripActions(res.FinalText))
	if out == "" {
		out = strings.TrimSpace(prompt.StripActions(res.Text))
	}
	if st.RepoAccess != store.RepoWrite {
		return out
	}
	changes, err := e.store.PendingChanges(ctx, run.ID)
	if err != nil {
		return out
	}
	if files := stagedBy(changes, st.ID); files != "" {
		out += "\n\nFiles staged by this step (read them with the repository tools):" + files
	}
	return out
}

// stagedBy lists the pending changes step stepID made, one "- path (verb)"
// line each, or "".
func stagedBy(changes []store.RunChange, stepID int64) string {
	var b strings.Builder
	for _, c := range changes {
		if c.RunStepID != stepID {
			continue
		}
		verb := "written"
		if c.Deleted {
			verb = "deleted"
		}
		fmt.Fprintf(&b, "\n- %s (%s)", c.Path, verb)
	}
	return b.String()
}

// earlierAttempt is the note for a step that runs again after a retry or a
// restart while changes of its earlier attempt are still pending, or "".
func (e *Engine) earlierAttempt(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep) string {
	if st.RepoAccess != store.RepoWrite {
		return ""
	}
	changes, err := e.store.PendingChanges(ctx, run.ID)
	if err != nil {
		log.Warn("list the earlier attempt's changes", "step", st.Name, "err", err)
		return ""
	}
	files := stagedBy(changes, st.ID)
	if files == "" {
		return ""
	}
	return "\n\n<earlier_attempt>\nAn earlier attempt at this step stopped before it finished. Its changes are still staged, and the repository tools already show them:" + files +
		"\nThey may be incomplete or wrong. Read them, keep what is right, fix or undo the rest, and continue from there instead of starting over.\n</earlier_attempt>"
}

// runCommit executes a commit step: it renders the commit message and
// commits the run's pending repository changes to the run branch. A human
// approval gate, when the step has one, has already passed.
func (e *Engine) runCommit(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep, data prompt.Data) stepOutcome {
	bg := context.WithoutCancel(ctx)
	fail := func(msg string) stepOutcome {
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepFailed, Error: msg})
		return stepOutcome{status: store.StepFailed, err: msg}
	}
	if e.opts.Committer == nil {
		return fail("committing is not available")
	}
	msg, err := optionalMessage(st.PromptTemplate, data)
	if err != nil {
		return fail("commit message template: " + err.Error())
	}
	if msg == "" {
		msg = fmt.Sprintf("%s: %s", run.WorkflowName, st.Name)
	}
	msg = fmt.Sprintf("%s\n\nCommitted by step %q of Copperforge run #%d.\nAgentFlow-Run: %d\n", msg, st.Name, run.ID, run.ID)
	if err := e.store.StartRunStep(ctx, st.ID, msg); err != nil {
		return stepOutcome{status: store.StepFailed, err: "start step: " + err.Error()}
	}
	e.broker.Publish(run.ID, Event{Type: EventStatus})
	summary, err := e.opts.Committer.CommitRun(bg, run.ID, msg)
	if err != nil {
		log.Warn("commit step failed", "step", st.Name, "err", err)
		return fail("commit: " + err.Error())
	}
	if err := e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepSucceeded, Output: summary}); err != nil {
		return stepOutcome{status: store.StepFailed, err: "save result: " + err.Error()}
	}
	log.Info("commit step succeeded", "step", st.Name)
	return stepOutcome{status: store.StepSucceeded, output: summary}
}

// optionalMessage renders a commit or merge message template, which may be
// empty (prompt.Render refuses an empty result, which is fine here).
func optionalMessage(tpl string, data prompt.Data) (string, error) {
	if strings.TrimSpace(tpl) == "" {
		return "", nil
	}
	msg, err := prompt.Render(tpl, data)
	if errors.Is(err, prompt.ErrEmptyOutput) {
		return "", nil
	}
	return strings.TrimSpace(msg), err
}

// runMerge executes a merge step: the run's branch is merged into the
// project's local default branch. Nothing is pushed.
func (e *Engine) runMerge(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep, data prompt.Data) stepOutcome {
	bg := context.WithoutCancel(ctx)
	fail := func(msg string) stepOutcome {
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepFailed, Error: msg})
		return stepOutcome{status: store.StepFailed, err: msg}
	}
	if e.opts.Merger == nil {
		return fail("merging is not available")
	}
	msg, err := optionalMessage(st.PromptTemplate, data)
	if err != nil {
		return fail("merge message template: " + err.Error())
	}
	if msg != "" {
		msg = fmt.Sprintf("%s\n\nMerged by step %q of Copperforge run #%d.\nAgentFlow-Run: %d\n", msg, st.Name, run.ID, run.ID)
	}
	if err := e.store.StartRunStep(ctx, st.ID, msg); err != nil {
		return stepOutcome{status: store.StepFailed, err: "start step: " + err.Error()}
	}
	e.broker.Publish(run.ID, Event{Type: EventStatus})
	summary, err := e.opts.Merger.MergeRun(bg, run.ID, msg)
	if err != nil {
		log.Warn("merge step failed", "step", st.Name, "err", err)
		return fail("merge: " + err.Error())
	}
	if err := e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepSucceeded, Output: summary}); err != nil {
		return stepOutcome{status: store.StepFailed, err: "save result: " + err.Error()}
	}
	log.Info("merge step succeeded", "step", st.Name)
	return stepOutcome{status: store.StepSucceeded, output: summary}
}

// forge returns the project's forge client for a step's tools, or nil. A
// failure only costs the step its issue tools, so it is logged, not fatal.
func (e *Engine) forge(ctx context.Context, log *slog.Logger, projectID int64) *forge.Client {
	if e.opts.Forges == nil {
		return nil
	}
	fc, err := e.opts.Forges.Forge(ctx, projectID)
	if err != nil {
		log.Warn("forge tools unavailable", "err", err)
		return nil
	}
	return fc
}

// runCloseTicket closes the ticket that started the run (issue #36), or for
// a manual run the one named by its ticket_id variable, with the rendered
// note. When the
// run has merged its branch, the note references the merge commit.
func (e *Engine) runCloseTicket(ctx context.Context, log *slog.Logger, run store.Run, st store.RunStep, data prompt.Data) stepOutcome {
	bg := context.WithoutCancel(ctx)
	fail := func(msg string) stepOutcome {
		_ = e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepFailed, Error: msg})
		return stepOutcome{status: store.StepFailed, err: msg}
	}
	if e.opts.Tickets == nil {
		return fail("closing tickets is not available")
	}
	ticketID := runTicket(run)
	if ticketID == 0 {
		return fail("the run has no ticket: it was not started by a ticket (manual runs may name one in a ticket_id variable)")
	}
	note, err := optionalMessage(st.PromptTemplate, data)
	if err != nil {
		return fail("note template: " + err.Error())
	}
	note = closeTicketNote(note, run, data)
	if err := e.store.StartRunStep(ctx, st.ID, note); err != nil {
		return stepOutcome{status: store.StepFailed, err: "start step: " + err.Error()}
	}
	e.broker.Publish(run.ID, Event{Type: EventStatus})
	summary, err := e.opts.Tickets.CloseTicket(bg, run.ProjectID, ticketID, run.ID, note)
	if err != nil {
		log.Warn("close-ticket step failed", "step", st.Name, "ticket", ticketID, "err", err)
		return fail("close ticket: " + err.Error())
	}
	if err := e.store.FinishRunStep(bg, run.ID, st.ID, store.StepResult{Status: store.StepSucceeded, Output: summary}); err != nil {
		return stepOutcome{status: store.StepFailed, err: "save result: " + err.Error()}
	}
	log.Info("close-ticket step succeeded", "step", st.Name, "ticket", ticketID)
	return stepOutcome{status: store.StepSucceeded, output: summary}
}

// runTicket is the ticket a close-ticket step closes: the one that started
// the run, else for a manual run a positive integer ticket_id variable, else
// 0. Webhook callers can set variables, so their runs never pick a ticket.
func runTicket(run store.Run) int64 {
	if run.TicketID > 0 {
		return run.TicketID
	}
	if run.Trigger != "manual" {
		return 0
	}
	id, err := strconv.ParseInt(strings.TrimSpace(run.Variables["ticket_id"]), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// closeTicketNote completes a close-ticket note: a default text when the
// template rendered nothing, and the merge commit unless the note already
// names it. The submitter reads the note, so it names no run, branch or
// workflow (the project log records which run closed the ticket).
func closeTicketNote(note string, run store.Run, data prompt.Data) string {
	if note == "" {
		note = "This ticket has been resolved."
	}
	if c := data.Run.MergeCommit; c != "" && !strings.Contains(note, c[:min(7, len(c))]) {
		note += fmt.Sprintf("\n\nMerged into %s as commit %s.", data.Project.DefaultBranch, c)
	}
	return note
}
