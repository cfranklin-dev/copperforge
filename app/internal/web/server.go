// Package web contains the HTTP server, handlers and templates.
package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"copperforge"
	"copperforge/internal/analyze"
	"copperforge/internal/chat"
	"copperforge/internal/config"
	"copperforge/internal/deploy"
	"copperforge/internal/download"
	"copperforge/internal/engine"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/logbuf"
	"copperforge/internal/nodes"
	"copperforge/internal/notify"
	"copperforge/internal/sandbox"
	"copperforge/internal/store"
)

// Server is the Copperforge HTTP server.
type Server struct {
	cfg       config.Config
	log       *slog.Logger
	store     *store.Store
	llm       llm.Client
	engine    *engine.Engine
	repos     *gitrepo.Recorder
	tmpl      *renderer
	throttle  *loginThrottle
	describe  describeThrottle // ticket description drafts per portal user (issue #76)
	scope     describeThrottle // ticket scope checks per portal user (issue #176)
	interpret describeThrottle // ticket interpreter calls per portal user (issue #106)
	// fetchFile downloads a file for an agent (issue #154); tests replace it.
	fetchFile func(ctx context.Context, url string) (download.File, error)
	mux       *http.ServeMux
	http      *http.Server

	// Background model calls (chat replies and repository
	// analyses) run under chatCtx, which shutdown cancels; chatWG tracks them.
	chatLive   *chat.Live
	chatCtx    context.Context
	chatCancel context.CancelFunc
	chatWG     sync.WaitGroup

	restart     func()       // stops the server for a restart (SetRestart; issue #124)
	logRing     *logbuf.Ring // Copperforge's last log lines (SetDiagnostics; issue #168)
	imports     importJobs   // import analyses running in this process (issue #170)
	version     string       // Copperforge's version, for the diagnostics export
	updaterSeen atomic.Int64 // when the host updater last polled, unix seconds (issue #129)
	restoreMu   sync.Mutex   // one instance import at a time

	balance balanceCache // navbar API balance estimate (issue #67)

	designKeyMu  sync.Mutex
	designKeyVal []byte // cached design site key (designKey)

	sites siteCache // extracted design sites of succeeded steps (issue #85)

	notifier *notify.Client // outbound run notifications (issue #91)

	runner agentBuilder // the runner service, which builds the node agent (issues #97, #126); nil = not configured

	deployAutofills autofillJobs[analyze.DeploySuggestion] // deployment settings autofills (issue #115)
	envAutofills    autofillJobs[analyze.EnvSuggestion]    // .env autofills (issue #185)

	summarizing sync.Map // commit summaries in progress, "<project>:<sha>" (issue #107)

	deployer     *deploy.Pipeline // deployments (issue #111)
	deployBroker *engine.Broker   // their live logs, keyed by deployment ID
	deploys      deployJobs       // running deployments, for cancel

	archives deployArchives // releases offered to nodes (issue #126)

	dbLocks projectLocks // a project's deployments vs its nightly database backups (issue #127)

	healthNow chan struct{} // asks the app health loop for a check now (issue #194)
	dbDumps   dbDumpJobs    // database dumps made for download (issue #127)

	envApplies envApplies // .env changes being applied to running apps (issue #183)

	ownPushes ownPushes // commits automatic sync pushed, to recognise their webhook echoes (issue #141)

	nodeBuilder *nodes.Builder // coppersmith agent builds (issue #126)
	nodeHub     *nodes.Hub     // connected node agents
	nodeBroker  *engine.Broker // live setup logs, keyed by node ID
	setups      nodeSetups     // running node setups
	shells      nodeShells     // node terminals (phase 3)
	logs        nodeLogs       // Logs tab viewers (phase 4)
	logRecs     autofillJobs[analyze.LogsReply]

	cfBase  string  // Cloudflare API base URL (issue #142); "" = the real one, tests use a fake
	cfZones cfZones // the account's zones, cached for the route form
}

// New builds a server with all routes registered.
// If client is nil, an Anthropic client that resolves its key via APIKey is used.
func New(cfg config.Config, log *slog.Logger, st *store.Store, client llm.Client) (*Server, error) {
	tmpl, err := newRenderer()
	if err != nil {
		return nil, err
	}
	s := &Server{cfg: cfg, log: log, store: st, tmpl: tmpl, throttle: newLoginThrottle(), mux: http.NewServeMux()}
	s.llm = client
	s.cfBase = cfg.CloudflareAPI
	s.chatLive = chat.NewLive()
	s.notifier = notify.New()
	s.chatCtx, s.chatCancel = context.WithCancel(context.Background())
	if s.llm == nil {
		s.llm = llm.NewAnthropic(s.APIKey)
	}
	if cfg.RunnerEnabled() {
		if s.runner, err = sandbox.NewClient(cfg.RunnerURL, cfg.RunnerToken); err != nil {
			return nil, err
		}
	}
	s.repos = gitrepo.NewRecorder(st, gitrepo.New(cfg.ReposDir(), cfg.GitAuthorName, cfg.GitAuthorEmail), log.With("component", "git"))
	s.engine = engine.New(st, s.llm, engine.NewBroker(), log.With("component", "engine"), engine.Options{
		Workers:    cfg.Workers,
		Catalog:    s.catalog,
		Fallbacks:  s.fallbacksEnabled,
		Recorder:   s.repos,
		Workspaces: s.repos,
		Committer:  s.repos,
		Merger:     mergeRefresher{s}, // the Recorder, plus a context refresh (issue #78)
		Tickets:    ticketCloser{s},
		Notifier:   runNotifier{s},
		Forges:     s.repos,
		DevNodes:   devNodes{s},
		StepTools:  stepTools{s},
	})
	s.fetchFile = download.New().Fetch
	s.deployBroker = engine.NewBroker()
	s.healthNow = make(chan struct{}, 1)
	s.deployer = s.newDeployer()
	s.nodeBuilder = &nodes.Builder{Dir: filepath.Join(cfg.DataDir, "coppersmith"), Source: copperforge.AgentSource, Log: log.With("component", "nodes")}
	if s.runner != nil {
		s.nodeBuilder.Build = s.runner.BuildAgent
	}
	s.nodeBroker = engine.NewBroker()
	s.nodeHub = &nodes.Hub{Store: st, Builder: s.nodeBuilder, Log: log.With("component", "nodes"), Events: nodeEvents{s}, Busy: s.nodeBusy}
	s.nodeBuilder.OnBuilt = func() { s.nodeHub.OfferUpdates(s.chatCtx) }
	s.routes()
	s.http = &http.Server{
		Addr:              cfg.Addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// No WriteTimeout: Server-Sent Events streams stay open for minutes.
		// Non-streaming handlers are bounded by request contexts instead.
		IdleTimeout: 120 * time.Second,
	}
	return s, nil
}

// warnTestSteps logs, at every start, the workflows that still hold test
// steps, which fail since sandboxes were removed (issue #128).
func (s *Server) warnTestSteps(ctx context.Context) {
	wfs, err := s.store.WorkflowsWithStepKind(ctx, store.StepTest)
	if err != nil {
		s.log.Warn("list workflows with test steps", "err", err)
		return
	}
	for _, wf := range wfs {
		_ = s.store.AddProjectEvent(ctx, wf.ProjectID, "warn", "workflow.test_steps",
			fmt.Sprintf("Workflow %q has test steps, which were removed with sandboxes: its runs fail at them. Delete them on the workflow page.", wf.Name))
	}
}

// agentBuilder builds the coppersmith node agent on the runner service
// (sandbox.Client; issue #126).
type agentBuilder interface {
	BuildAgent(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error)
}

// handleOldDevTab sends the removed Dev & sandbox tab's addresses (issue
// #128) to the Deploy tab.
func (s *Server) handleOldDevTab(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	http.Redirect(w, r, "/projects/"+itoa64(id)+"/deploy", http.StatusMovedPermanently)
}

// Handler returns the root handler with the global middleware applied.
func (s *Server) Handler() http.Handler {
	return chain(s.mux, s.recoverPanics, s.logRequests, securityHeaders, limitBody, s.authenticate)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.Handle("GET /static/", staticHandler())

	s.mux.HandleFunc("GET /login", s.handleLoginForm)
	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	s.mux.HandleFunc("GET /{$}", s.handleDashboard)

	s.mux.HandleFunc("GET /projects", s.handleProjects)
	s.mux.HandleFunc("GET /projects/new", s.handleProjectWizard) // issue #125
	s.mux.HandleFunc("GET /projects/new/basic", s.handleProjectNew)
	s.mux.HandleFunc("POST /projects/new/form", s.handleWizardForm)
	s.mux.HandleFunc("POST /projects/new/plan", s.handleWizardPlan)
	s.mux.HandleFunc("POST /projects/new/build", s.handleWizardBuild)
	s.mux.HandleFunc("GET /projects/{id}/setup", s.handleProjectSetup)
	s.mux.HandleFunc("GET /projects/{id}/setup/status", s.handleProjectSetupStatus)
	s.mux.HandleFunc("POST /projects/{id}/setup/members", s.handleProjectSetupMembers)
	s.mux.HandleFunc("GET /projects/import", s.handleProjectImportForm)
	s.mux.HandleFunc("POST /projects/import", s.handleProjectImport)
	s.mux.HandleFunc("POST /projects", s.handleProjectSave)
	s.mux.HandleFunc("POST /projects/columns", s.handleProjectColumns) // issue #194
	s.mux.HandleFunc("GET /projects/{id}", s.handleProject)
	s.mux.HandleFunc("GET /projects/{id}/agents", s.handleProjectAgents)
	s.mux.HandleFunc("GET /projects/{id}/docs", s.handleProjectDocs)
	s.mux.HandleFunc("POST /projects/{id}/docs/regenerate", s.handleDocsRegenerate)
	s.mux.HandleFunc("POST /projects/{id}/docs/auto", s.handleDocsAuto) // issue #180
	s.mux.HandleFunc("GET /projects/{id}/edit", s.handleProjectEdit)
	s.mux.HandleFunc("POST /projects/{id}", s.handleProjectSave)
	s.mux.HandleFunc("POST /projects/{id}/delete", s.handleProjectDelete)
	s.mux.HandleFunc("POST /projects/{id}/repo/check", s.handleRepoCheck)
	s.mux.HandleFunc("POST /projects/{id}/repo/import", s.unlessReconciling(s.handleRepoImport))
	s.mux.HandleFunc("GET /projects/{id}/analyze", s.handleAnalyzeConfirm)
	s.mux.HandleFunc("POST /projects/{id}/analyze", s.handleAnalyzeStart)
	s.mux.HandleFunc("GET /projects/{id}/analysis", s.handleAnalysisStatus)
	s.mux.HandleFunc("POST /projects/{id}/repo/forget-host-key", s.handleRepoForgetHostKey)
	s.mux.HandleFunc("POST /projects/{id}/repo/deploy-key", s.handleRepoNewDeployKey)
	s.mux.HandleFunc("GET /projects/{id}/tickets", s.handleProjectTickets)
	s.mux.HandleFunc("POST /projects/{id}/ticket-triggers", s.handleTicketTriggersSave)
	s.mux.HandleFunc("GET /projects/{id}/workflows", s.handleProjectWorkflows)
	s.mux.HandleFunc("GET /projects/{id}/cost", s.handleProjectCost)
	s.mux.HandleFunc("GET /projects/{id}/git", s.handleProjectGit)
	s.mux.HandleFunc("POST /projects/{id}/sync/toggle", s.handleSyncToggle) // automatic sync (issue #141)
	s.mux.HandleFunc("POST /projects/{id}/sync/rotate", s.handleSyncRotate)
	s.mux.HandleFunc("POST /projects/{id}/sync/forgejo", s.handleSyncForgejo)
	s.mux.HandleFunc("GET /projects/{id}/branches", s.handleProjectBranches)
	s.mux.HandleFunc("POST /projects/{id}/branches/merge", s.unlessReconciling(s.handleBranchMerge))
	s.mux.HandleFunc("POST /projects/{id}/branches/push", s.handleBranchPush)
	s.mux.HandleFunc("POST /projects/{id}/branches/revert", s.unlessReconciling(s.handleBranchRevert))
	s.mux.HandleFunc("POST /projects/{id}/branches/resolve", s.unlessReconciling(s.handleBranchResolve))
	s.mux.HandleFunc("GET /projects/{id}/branches/{env}/files", s.handleBranchFiles) // issue #172
	s.mux.HandleFunc("POST /projects/{id}/branches/{env}/files", s.unlessReconciling(s.handleBranchUpload))
	s.mux.HandleFunc("GET /projects/{id}/branches/{env}/raw", s.handleBranchFileRaw)
	s.mux.HandleFunc("GET /projects/{id}/commits/{sha}", s.handleCommitView)
	s.mux.HandleFunc("POST /projects/{id}/commits/{sha}/summary", s.handleCommitSummary)
	s.mux.HandleFunc("GET /projects/{id}/download", s.handleProjectDownload)
	s.mux.HandleFunc("GET /projects/{id}/logs", s.handleProjectLogs)
	s.mux.HandleFunc("GET /projects/{id}/docker", s.handleProjectDocker) // container templates (issue #143)
	s.mux.HandleFunc("POST /projects/{id}/docker/services", s.unlessReconciling(s.handleDockerAdd))
	s.mux.HandleFunc("POST /projects/{id}/docker/services/{name}", s.unlessReconciling(s.handleDockerService))
	s.mux.HandleFunc("POST /projects/{id}/docker/services/{name}/delete", s.unlessReconciling(s.handleDockerServiceDelete))
	s.mux.HandleFunc("POST /projects/{id}/docker/storage", s.unlessReconciling(s.handleDockerStorage))
	s.mux.HandleFunc("POST /projects/{id}/docker/compile", s.unlessReconciling(s.handleDockerCompile))
	s.mux.HandleFunc("POST /projects/{id}/docker/proposals/{pid}/{action}", s.unlessReconciling(s.handleDockerProposal))
	s.mux.HandleFunc("GET /projects/{id}/env", s.handleProjectEnv) // .env files (issue #183)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}", s.handleEnvText)
	s.mux.HandleFunc("GET /projects/{id}/env/autofill", s.handleEnvAutofillPoll) // issue #185
	s.mux.HandleFunc("POST /projects/{id}/env/autofill", s.handleEnvAutofill)
	s.mux.HandleFunc("POST /projects/{id}/env/autofill/discard", s.handleEnvAutofillDiscard)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/form", s.handleEnvForm)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/vars", s.handleEnvSet)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/vars/delete", s.handleEnvDelete)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/reveal", s.handleEnvReveal)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/import", s.handleEnvImport)
	s.mux.HandleFunc("POST /projects/{id}/env/{env}/apply", s.unlessReconciling(s.handleEnvApply))
	s.mux.HandleFunc("GET /projects/{id}/deploy", s.handleProjectDeploy)
	s.mux.HandleFunc("POST /projects/{id}/deploy", s.handleDeploySave)
	s.mux.HandleFunc("POST /projects/{id}/deploy/promote", s.unlessReconciling(s.handleDeployPromote))
	s.mux.HandleFunc("GET /projects/{id}/deploy/conflict", s.handleProdConflict) // issue #166
	s.mux.HandleFunc("POST /projects/{id}/deploy/conflict", s.unlessReconciling(s.handleProdConflictManual))
	s.mux.HandleFunc("POST /projects/{id}/deploy/conflict/resolve", s.unlessReconciling(s.handleProdConflictResolve))
	s.mux.HandleFunc("POST /projects/{id}/deploy/run", s.handleDeployRun)
	s.mux.HandleFunc("POST /projects/{id}/deploy/dev", s.handleDeployDev)
	s.mux.HandleFunc("POST /projects/{id}/deploy/{env}/off", s.unlessReconciling(s.handleAppOff)) // issue #194
	s.mux.HandleFunc("POST /projects/{id}/deploy/{env}/on", s.unlessReconciling(s.handleAppOn))
	// Issue #126: nodes replaced SSH keys and cloud servers.
	s.mux.HandleFunc("POST /projects/{id}/deploy/key", s.handleDeployGone)
	s.mux.HandleFunc("POST /projects/{id}/deploy/forget-host-key", s.handleDeployGone)
	s.mux.HandleFunc("POST /projects/{id}/deploy/server", s.handleDeployGone)
	s.mux.HandleFunc("POST /projects/{id}/deploy/forget-server", s.handleDeployGone)
	s.mux.HandleFunc("POST /projects/{id}/deploy/autofill", s.handleDeployAutofill)
	s.mux.HandleFunc("GET /projects/{id}/deploy/autofill", s.handleDeployAutofillPoll)
	s.mux.HandleFunc("POST /projects/{id}/deploy/db/dump", s.handleDBDumpStart) // issue #127
	s.mux.HandleFunc("GET /projects/{id}/deploy/db/dump", s.handleDBDumpPoll)
	s.mux.HandleFunc("POST /projects/{id}/deploy/db/download", s.handleDBDumpDownload)
	s.mux.HandleFunc("GET /deployments/{id}", s.handleDeployment)
	s.mux.HandleFunc("GET /deployments/{id}/panel", s.handleDeploymentPanel)
	s.mux.HandleFunc("GET /deployments/{id}/events", s.handleDeploymentEvents)
	s.mux.HandleFunc("POST /deployments/{id}/cancel", s.handleDeploymentCancel)
	s.mux.HandleFunc("POST /deployments/{id}/override", s.handleDeploymentOverride)
	s.mux.HandleFunc("POST /deployments/{id}/troubleshoot", s.handleTroubleshootStart)
	s.mux.HandleFunc("GET /deployments/{id}/troubleshoot", s.handleTroubleshootPanel)
	// The Dev & sandbox tab was removed (issue #128): old addresses go to
	// the Deploy tab, where the dev node is.
	s.mux.HandleFunc("GET /projects/{id}/dev", s.handleOldDevTab)
	s.mux.HandleFunc("GET /projects/{id}/sandbox", s.handleOldDevTab)

	s.mux.HandleFunc("GET /tickets", s.handleTickets)
	s.mux.HandleFunc("GET /tickets/{id}", s.handleTicket)
	s.mux.HandleFunc("GET /tickets/{id}/images/{n}", s.handleTicketImage)
	s.mux.HandleFunc("GET /tickets/{id}/work", s.handleTicketWork)
	s.mux.HandleFunc("POST /tickets/{id}", s.handleTicketTriage)
	s.mux.HandleFunc("POST /tickets/{id}/comments", s.handleTicketComment)
	s.mux.HandleFunc("POST /tickets/{id}/delete", s.handleTicketDelete)
	s.mux.HandleFunc("POST /tickets/{id}/mirror", s.handleTicketMirror)
	s.mux.HandleFunc("POST /tickets/{id}/questions/skip", s.handleTicketQuestionsSkip)
	s.mux.HandleFunc("POST /tickets/{id}/rerun", s.handleTicketRerun) // issue #190
	s.mux.HandleFunc("POST /tickets/{id}/scope/{action}", s.handleTicketScope)
	s.mux.HandleFunc("GET /projects/{id}/scope/{cid}", s.handleScopeChange)
	s.mux.HandleFunc("POST /projects/{id}/scope/{cid}/{action}", s.handleScopeChangeDecide)

	s.mux.HandleFunc("GET /users", s.handleUsers)
	s.mux.HandleFunc("GET /users/new", s.handleUserNew)
	s.mux.HandleFunc("POST /users", s.handleUserSave)
	s.mux.HandleFunc("GET /users/{id}/edit", s.handleUserEdit)
	s.mux.HandleFunc("POST /users/{id}", s.handleUserSave)
	s.mux.HandleFunc("POST /users/{id}/delete", s.handleUserDelete)

	// Ticket portal for non-admin users (issue #30); see userPath.
	s.mux.HandleFunc("GET /portal", s.handlePortal)
	s.mux.HandleFunc("GET /portal/theme", s.handlePortalTheme)
	s.mux.HandleFunc("GET /portal/tickets/new", s.handlePortalTicketNew)
	s.mux.HandleFunc("POST /portal/tickets", s.handlePortalTicketCreate)
	s.mux.HandleFunc("POST /portal/tickets/describe", s.handlePortalTicketDescribe)
	s.mux.HandleFunc("GET /portal/tickets/{id}", s.handlePortalTicket)
	s.mux.HandleFunc("GET /portal/tickets/{id}/images/{n}", s.handlePortalTicketImage)
	s.mux.HandleFunc("GET /portal/tickets/{id}/work", s.handlePortalTicketWork)
	s.mux.HandleFunc("POST /portal/tickets/{id}/comments", s.handlePortalTicketComment)
	s.mux.HandleFunc("POST /portal/tickets/{id}/confirm", s.handlePortalTicketConfirm)
	s.mux.HandleFunc("POST /portal/tickets/{id}/answers", s.handlePortalTicketAnswers)

	s.mux.HandleFunc("GET /agents", s.handleAgents)
	s.mux.HandleFunc("GET /agents/new", s.handleAgentNew)
	s.mux.HandleFunc("POST /agents", s.handleAgentSave)
	s.mux.HandleFunc("GET /agents/{id}/edit", s.handleAgentEdit)
	s.mux.HandleFunc("POST /agents/{id}", s.handleAgentSave)
	s.mux.HandleFunc("POST /agents/{id}/delete", s.handleAgentDelete)
	s.mux.HandleFunc("POST /agents/{id}/clone", s.handleAgentClone)

	s.mux.HandleFunc("GET /workflows", s.handleWorkflows)
	s.mux.HandleFunc("GET /workflows/new", s.handleWorkflowNew)
	s.mux.HandleFunc("POST /workflows", s.handleWorkflowSave)
	s.mux.HandleFunc("GET /workflows/{id}", s.handleWorkflow)
	s.mux.HandleFunc("GET /workflows/{id}/edit", s.handleWorkflowEdit)
	s.mux.HandleFunc("POST /workflows/{id}", s.handleWorkflowSave)
	s.mux.HandleFunc("POST /workflows/{id}/delete", s.handleWorkflowDelete)
	s.mux.HandleFunc("POST /workflows/{id}/clone", s.handleWorkflowClone)
	s.mux.HandleFunc("POST /workflows/{id}/toggle", s.handleWorkflowToggle)
	s.mux.HandleFunc("GET /workflows/{id}/steps", s.handleStepsView)
	s.mux.HandleFunc("POST /workflows/{id}/steps", s.handleStepCreate)
	s.mux.HandleFunc("GET /workflows/{id}/steps/{sid}/edit", s.handleStepEdit)
	s.mux.HandleFunc("POST /workflows/{id}/steps/{sid}", s.handleStepUpdate)
	s.mux.HandleFunc("POST /workflows/{id}/steps/{sid}/move", s.handleStepMove)
	s.mux.HandleFunc("POST /workflows/{id}/steps/{sid}/delete", s.handleStepDelete)

	s.mux.HandleFunc("POST /workflows/{id}/variables", s.handleVariableSave)
	s.mux.HandleFunc("POST /workflows/{id}/variables/{vid}", s.handleVariableSave)
	s.mux.HandleFunc("POST /workflows/{id}/variables/{vid}/delete", s.handleVariableDelete)
	s.mux.HandleFunc("POST /workflows/{id}/runs", s.handleRunStart)
	s.mux.HandleFunc("POST /workflows/{id}/estimate", s.handleWorkflowEstimate)
	s.mux.HandleFunc("POST /workflows/{id}/webhook/toggle", s.handleWebhookToggle)
	s.mux.HandleFunc("POST /workflows/{id}/webhook/rotate", s.handleWebhookRotate)
	s.mux.HandleFunc("POST /workflows/{id}/webhook/forgejo", s.handleForgejoHook)
	s.mux.HandleFunc("POST /settings/notifications", s.handleNotifySettingsSave)
	s.mux.HandleFunc("POST /settings/notifications/test", s.handleNotifyTest)
	s.mux.HandleFunc("POST /projects/{id}/notifications", s.handleNotifyProjectSave)
	s.mux.HandleFunc("POST /projects/{id}/cost-cap", s.handleProjectCostCap)
	s.mux.HandleFunc("GET /workflows/{id}/export", s.handleWorkflowExport)
	s.mux.HandleFunc("GET /projects/{id}/workflows/export", s.handleProjectWorkflowsExport)
	s.mux.HandleFunc("POST /projects/{id}/workflows/import", s.handleWorkflowsImport)
	s.mux.HandleFunc("POST /projects/{id}/notifications/test", s.handleNotifyTest)
	s.mux.HandleFunc("POST /workflows/{id}/schedule", s.handleScheduleSave)
	s.mux.HandleFunc("POST /workflows/{id}/schedule/toggle", s.handleScheduleToggle)
	s.mux.HandleFunc("POST /workflows/{id}/schedule/delete", s.handleScheduleDelete)
	s.mux.HandleFunc("POST /hooks/workflows/{id}", s.handleWebhook)
	s.mux.HandleFunc("POST /hooks/projects/{id}/push", s.handleProjectPushHook) // automatic sync (issue #141)
	s.mux.HandleFunc("GET /runs", s.handleRuns)
	s.mux.HandleFunc("GET /runs/{id}", s.handleRun)
	s.mux.HandleFunc("GET /runs/{id}/panel", s.handleRunPanel)
	s.mux.HandleFunc("GET /runs/{id}/conflict", s.handleRunConflict)
	s.mux.HandleFunc("GET /runs/{id}/events", s.handleRunEvents)
	s.mux.HandleFunc("GET /runs/{id}/steps/{sid}/preview", s.handleStepPreview)
	s.mux.HandleFunc("GET /design/{token}/{file...}", s.handleDesignSite)
	s.mux.HandleFunc("POST /runs/{id}/cancel", s.handleRunCancel)
	s.mux.HandleFunc("POST /runs/{id}/approve", s.handleRunApprove)
	s.mux.HandleFunc("POST /runs/{id}/changes/drop", s.handleRunDropChange)
	s.mux.HandleFunc("GET /runs/{id}/steps/{sid}/rerun", s.handleRerunForm)
	s.mux.HandleFunc("POST /runs/{id}/steps/{sid}/rerun", s.handleRerun)
	s.mux.HandleFunc("POST /runs/{id}/reject", s.handleRunReject)
	s.mux.HandleFunc("POST /runs/{id}/retry", s.handleRunRetry)
	s.mux.HandleFunc("POST /runs/{id}/save", s.handleRunSave)
	s.mux.HandleFunc("POST /runs/{id}/push", s.handleRunPush)

	s.mux.HandleFunc("GET /chat", s.handleChatPage)
	s.mux.HandleFunc("GET /chat/{id}", s.handleChatPage)
	s.mux.HandleFunc("POST /chat", s.handleChatSend)
	s.mux.HandleFunc("POST /chat/new", s.handleChatNew)
	s.mux.HandleFunc("POST /chat/estimate", s.handleChatEstimate)
	s.mux.HandleFunc("GET /chat/messages/{id}", s.handleChatMessage)
	s.mux.HandleFunc("GET /chat/messages/{id}/events", s.handleChatEvents)

	s.mux.HandleFunc("GET /activity", s.handleActivity)
	s.mux.HandleFunc("GET /approvals", s.handleApprovals) // issue #194

	// Colour themes (issue #175): /theme and /themes/ are for everyone
	// signed in, the rest for administrators.
	s.mux.HandleFunc("GET /themes/{file}", s.handleThemeCSS)
	s.mux.HandleFunc("POST /theme", s.handleThemePick)
	s.mux.HandleFunc("POST /settings/themes", s.handleThemeImport)
	s.mux.HandleFunc("GET /settings/themes/{key}/export", s.handleThemeExport)
	s.mux.HandleFunc("POST /settings/themes/{key}/delete", s.handleThemeDelete)

	// MCP server (issue #174): public route, handleMCP checks the token.
	s.mux.HandleFunc(mcpPath, s.handleMCP)
	s.mux.HandleFunc("POST /settings/mcp", s.handleMCPToggle)
	s.mux.HandleFunc("POST /settings/mcp/tokens", s.handleMCPTokenCreate)
	s.mux.HandleFunc("POST /settings/mcp/tokens/{id}/revoke", s.handleMCPTokenRevoke)

	s.mux.HandleFunc("GET /settings", s.handleSettings)
	s.mux.HandleFunc("POST /settings", s.handleSettingsSave)
	s.mux.HandleFunc("POST /settings/test", s.handleSettingsTest)
	s.mux.HandleFunc("POST /settings/tech", s.handleTechPrefsSave) // issue #184
	s.mux.HandleFunc("POST /settings/balance", s.handleBalanceSave)
	s.mux.HandleFunc("GET /settings/update", s.handleUpdateStatus) // issue #129
	s.mux.HandleFunc("POST /settings/update/check", s.handleUpdateCheck)
	s.mux.HandleFunc("POST /settings/update/apply", s.handleUpdateApply)
	s.mux.HandleFunc("GET /updater/poll", s.handleUpdaterPoll)
	s.mux.HandleFunc("POST /updater/report", s.handleUpdaterReport)
	s.mux.HandleFunc("POST /settings/backup/export", s.handleBackupExport)    // issue #124
	s.mux.HandleFunc("POST /settings/diagnostics", s.handleDiagnosticsExport) // issue #168
	// Import wizard (issue #170).
	s.mux.HandleFunc("GET /projects/{id}/import", s.handleImportPage)
	s.mux.HandleFunc("POST /projects/{id}/import/retry", s.handleImportRetry)
	s.mux.HandleFunc("POST /projects/{id}/import/analyze", s.handleImportAnalyze)
	s.mux.HandleFunc("POST /projects/{id}/import/skip", s.handleImportSkip)
	s.mux.HandleFunc("POST /projects/{id}/import/start", s.handleImportStart)
	s.mux.HandleFunc("POST /projects/{id}/import/merge", s.handleImportMerge)
	s.mux.HandleFunc("POST /projects/{id}/import/continue", s.handleImportContinue)
	s.mux.HandleFunc("POST /projects/{id}/import/edit", s.handleImportEdit)
	s.mux.HandleFunc("POST /projects/{id}/import/confirm", s.handleImportConfirm)
	// Project reconcile (issue #178), on the import wizard's machinery.
	s.mux.HandleFunc("GET /projects/{id}/reconcile", s.handleReconcilePage)
	s.mux.HandleFunc("POST /projects/{id}/reconcile", s.handleReconcileBegin)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/analyze", s.handleImportAnalyze)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/skip", s.handleImportSkip)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/start", s.handleReconcileStart)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/continue", s.handleReconcileContinue)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/parts/{action}", s.handleReconcileDecide)
	s.mux.HandleFunc("POST /projects/{id}/reconcile/discard", s.handleReconcileDiscard)
	s.mux.HandleFunc("POST "+backupImportPath, s.handleBackupImport)
	s.mux.HandleFunc("POST /settings/backup/cancel", s.handleBackupCancel)
	s.mux.HandleFunc("POST /settings/deployments", s.handleDeploySettingsSave)
	s.mux.HandleFunc("POST /settings/forgejo", s.handleForgejoSave)
	s.mux.HandleFunc("POST /settings/forgejo/test", s.handleForgejoTest)
	s.mux.HandleFunc("GET /forgejo/repos", s.handleForgejoRepos)
	s.mux.HandleFunc("POST /forgejo/import", s.handleForgejoImport)

	// Nodes (issue #126): administrator pages, then the agents' own routes
	// (public, see node_agent.go).
	s.mux.HandleFunc("GET /nodes", s.handleNodes)
	s.mux.HandleFunc("GET /nodes/new", s.handleNodeNew)
	s.mux.HandleFunc("POST /nodes", s.handleNodeCreate)
	s.mux.HandleFunc("GET /nodes/{id}", s.handleNode)
	s.mux.HandleFunc("GET /nodes/{id}/status", s.handleNodeStatus)
	s.mux.HandleFunc("GET /nodes/{id}/{tab}", s.handleNode)
	s.mux.HandleFunc("POST /nodes/{id}/approve", s.handleNodeApprove)
	s.mux.HandleFunc("POST /nodes/{id}/join", s.handleNodeJoin)
	s.mux.HandleFunc("POST /nodes/{id}/delete", s.handleNodeDelete)
	s.mux.HandleFunc("POST /nodes/{id}/settings", s.handleNodeSettingsSave)
	s.mux.HandleFunc("POST /nodes/{id}/setup", s.handleNodeSetupRerun)
	s.mux.HandleFunc("POST /nodes/{id}/update", s.handleNodeUpdate)
	s.mux.HandleFunc("GET /nodes/{id}/update", s.handleNodeUpdateCard)
	s.mux.HandleFunc("GET /nodes/{id}/setup/panel", s.handleNodeSetupPanel)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/on", s.handleTunnelOn) // Cloudflare tunnels (issue #142)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/off", s.handleTunnelOff)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/form", s.handleTunnelForm)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/routes", s.handleTunnelRouteSave)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/routes/{rid}", s.handleTunnelRouteSave)
	s.mux.HandleFunc("POST /nodes/{id}/tunnels/routes/{rid}/delete", s.handleTunnelRouteDelete)
	s.mux.HandleFunc("POST /settings/cloudflare", s.handleCloudflareSave)
	s.mux.HandleFunc("POST /settings/cloudflare/test", s.handleCloudflareTest)
	s.mux.HandleFunc("GET /nodes/{id}/setup/events", s.handleNodeSetupEvents)
	s.mux.HandleFunc("POST /nodes/{id}/shell", s.handleNodeShellOpen)
	s.mux.HandleFunc("GET /nodes/{id}/shell/ws", s.handleNodeShellWS)
	s.mux.HandleFunc("GET /nodes/{id}/shell/{sid}", s.handleNodeShellView)
	s.mux.HandleFunc("POST /nodes/{id}/shell/{sid}/delete", s.handleNodeShellDelete)
	s.mux.HandleFunc("GET /nodes/{id}/logs/events", s.handleNodeLogEvents)
	s.mux.HandleFunc("POST /nodes/{id}/logs/sources", s.handleNodeLogSourcesSave)
	s.mux.HandleFunc("POST /nodes/{id}/logs/recommend", s.handleNodeLogsRecommend)
	s.mux.HandleFunc("GET /nodes/{id}/logs/recommend", s.handleNodeLogsRecommendPoll)
	s.mux.HandleFunc("POST /settings/nodes", s.handleNodeURLSave)
	s.mux.HandleFunc("GET /agent/install.sh", s.handleAgentInstall)
	s.mux.HandleFunc("GET /agent/download/{arch}", s.handleAgentDownload)
	s.mux.HandleFunc("POST /agent/enroll", s.handleAgentEnroll)
	s.mux.HandleFunc("GET /agent/connect", s.handleAgentConnect)
	s.mux.HandleFunc("GET /agent/deployments/{id}/archive", s.handleAgentArchive)
	s.mux.HandleFunc("/", s.notFound)
}

func staticHandler() http.Handler {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r) // no directory listings
			return
		}
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=300")
		}
		files.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Error("health: database unreachable", "err", err)
		http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// Run serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	s.log.Info("http server listening", "addr", ln.Addr().String())

	// Request contexts derive from ctx so long-lived SSE streams end on shutdown.
	s.http.BaseContext = func(net.Listener) context.Context { return ctx }

	if err := s.engine.Start(ctx); err != nil {
		ln.Close()
		return err
	}
	defer s.engine.Wait()

	// Chat replies cannot resume after a restart; mark leftovers as failed.
	if n, err := s.store.FailStreamingChatMessages(ctx, "interrupted: the server restarted"); err != nil {
		s.log.Warn("reset chat replies", "err", err)
	} else if n > 0 {
		s.log.Info("marked interrupted chat replies as failed", "count", n)
	}
	if n, err := s.store.FailRunningAnalyses(ctx, "interrupted: the server restarted"); err != nil {
		s.log.Warn("reset repository analyses", "err", err)
	} else if n > 0 {
		s.log.Info("marked interrupted repository analyses as failed", "count", n)
	}
	if err := s.store.FailScopeDrafts(ctx, "Interrupted: the server restarted"); err != nil { // issue #176
		s.log.Warn("reset scope change drafts", "err", err)
	}
	// Deployments are never resumed: a half-run deploy is failed.
	if n, err := s.store.FailActiveDeployments(ctx, "interrupted: the server restarted"); err != nil {
		s.log.Warn("reset deployments", "err", err)
	} else if n > 0 {
		s.log.Info("marked interrupted deployments as failed", "count", n)
	}
	// Tunnel installs and removals are not resumed either (issue #142).
	if err := s.store.FailInterruptedTunnels(ctx); err != nil {
		s.log.Warn("reset tunnels", "err", err)
	}
	if n, err := s.migrateTemplates(ctx); err != nil { // issue #143
		s.log.Warn("migrate deployment types to container templates", "err", err)
	} else if n > 0 {
		s.log.Info("migrated deployment types to container templates", "projects", n)
	}
	s.warnTestSteps(ctx)                                  // issue #128
	if n, err := s.syncGlobalWorkflows(ctx); err != nil { // issue #122
		s.log.Warn("sync global workflows", "err", err)
	} else if n > 0 {
		s.log.Info("synced global workflows", "changed", n)
	}
	if n, err := s.store.FailRunningTroubleshoots(ctx, "interrupted: the server restarted"); err != nil {
		s.log.Warn("reset deployment troubleshooting", "err", err)
	} else if n > 0 {
		s.log.Info("marked interrupted deployment troubleshooting as failed", "count", n)
	}
	// Node shells (issue #126) died with the restart.
	if _, err := s.store.CloseOpenNodeShells(ctx, "Copperforge restarted"); err != nil {
		s.log.Warn("close node shells", "err", err)
	}
	// Node setups (issue #126) run again when their agents reconnect.
	if n, err := s.store.FailRunningNodeSetups(ctx, "interrupted: Copperforge restarted"); err != nil {
		s.log.Warn("reset node setups", "err", err)
	} else if n > 0 {
		s.log.Info("marked interrupted node setups as failed", "count", n)
	}
	defer func() { s.chatCancel(); s.chatWG.Wait() }()
	// Nightly database backups (issue #127).
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.dbBackupLoop(s.chatCtx)
	}()
	// Whether the deployed apps answer, about once a minute (issue #194).
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.appHealthLoop(s.chatCtx)
	}()
	// Resolved tickets nobody confirmed close after a week (issue #161).
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.ticketAutoCloseLoop(s.chatCtx)
	}()

	errc := make(chan error, 2)
	go func() { errc <- s.http.Serve(ln) }()
	go s.maintenance(ctx)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), s.cfg.ShutdownTimeout)
	defer cancel()
	if err := s.http.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// maintenance periodically removes expired sessions and trims the activity log.
func (s *Server) maintenance(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := s.store.DeleteExpiredSessions(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("purge sessions", "err", err)
		} else if n > 0 {
			s.log.Info("purged expired sessions", "count", n)
		}
		if err := s.store.PruneEvents(ctx, 10000); err != nil && ctx.Err() == nil {
			s.log.Warn("prune events", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
