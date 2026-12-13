package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/dotenv"
	"copperforge/internal/engine"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// LogStep is the step ID deployment log text is published under on the
// deployment broker (one stream per deployment).
const LogStep = 1

// MaxLog caps the stored log; output past it is streamed but not kept.
const MaxLog = 512 << 10

// Repos reads the commit to deploy (gitrepo.Manager).
type Repos interface {
	Tarball(ctx context.Context, projectID int64, commit string) ([]byte, error)
	ReadTree(ctx context.Context, projectID int64, commit string, maxFile, maxTotal int) (gitrepo.TreeFiles, error)
}

// Pipeline runs deployments. Every field but the timings is required.
type Pipeline struct {
	Store *store.Store
	Repos Repos
	LLM   llm.Client
	Model func(context.Context) llm.Model // the review model, looked up in the catalog
	// TroubleshootModel looks up TroubleshootModel in the catalog and
	// Fallbacks reports whether refusal fallbacks are on (issue #114);
	// both may be nil.
	TroubleshootModel func(context.Context) llm.Model
	Fallbacks         func(context.Context) bool
	Nodes             NodeRunner   // reaches the nodes (issue #126)
	HTTP              *http.Client // health checks
	Broker            *engine.Broker
	Log               *slog.Logger

	VerifyWait time.Duration // retrying the health check; 0 = 2 minutes
	Poll       time.Duration // between retries; 0 = 5 seconds
}

func (p *Pipeline) wait(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// sleep waits for the poll interval or the end of ctx.
func (p *Pipeline) sleep(ctx context.Context) error {
	t := time.NewTimer(p.wait(p.Poll, 5*time.Second))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// logBuf collects a deployment's log, streams it to the broker and saves
// it every few seconds so a page reload shows it.
type logBuf struct {
	mu      sync.Mutex
	b       strings.Builder
	full    bool
	secrets []string
	id      int64
	broker  *engine.Broker
	saved   time.Time
	save    func(string)
	// saves hands snapshots to a goroutine (startSaver): Write runs on the
	// node hub's read loop for node output, which must not wait on the DB.
	saves chan string
}

// startSaver saves snapshots in the background until stop is called; a
// newer snapshot replaces one not saved yet.
func (l *logBuf) startSaver() (stop func()) {
	ch := make(chan string, 1)
	l.mu.Lock()
	l.saves = ch
	l.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for snap := range ch {
			l.save(snap)
		}
	}()
	return func() {
		l.mu.Lock()
		close(l.saves)
		l.saves = nil
		l.mu.Unlock()
		<-done
	}
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	secrets := l.secrets
	l.mu.Unlock()
	text := Scrub(string(p), secrets...)
	l.mu.Lock()
	switch {
	case l.full:
	case l.b.Len()+len(text) > MaxLog:
		l.b.WriteString("\n(log truncated: the rest is not stored)\n")
		l.full = true
	default:
		l.b.WriteString(text)
	}
	if time.Since(l.saved) > 2*time.Second && l.saves != nil {
		l.saved = time.Now()
		snap := l.b.String()
		select {
		case l.saves <- snap:
		default:
			select { // replace the snapshot still waiting
			case <-l.saves:
			default:
			}
			select {
			case l.saves <- snap:
			default:
			}
		}
	}
	l.mu.Unlock()
	l.broker.AppendLive(l.id, LogStep, text)
	return len(p), nil
}

// hide adds secrets to scrub from what is written from now on.
func (l *logBuf) hide(secrets []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.secrets = append(l.secrets[:len(l.secrets):len(l.secrets)], secrets...)
}

func (l *logBuf) Printf(format string, args ...any) {
	_, _ = fmt.Fprintf(l, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Run executes deployment id to the end. It is called in the background
// (one per project at a time; store.CreateDeployment enforces it); ctx is
// canceled by a person's cancel or by shutdown.
func (p *Pipeline) Run(ctx context.Context, id int64) {
	wctx := context.WithoutCancel(ctx)
	d, err := p.Store.GetDeployment(wctx, id)
	if err != nil {
		p.Log.Error("deployment: load", "deployment", id, "err", err)
		return
	}
	sec, _ := p.Store.DeploySecrets(wctx, d.ProjectID)
	log := &logBuf{id: id, broker: p.Broker, secrets: sec.All(), saved: time.Now(),
		save: func(s string) { _ = p.Store.SaveDeploymentLog(wctx, id, s) }}
	p.Broker.StartLive(id, LogStep)
	stopSaver := log.startSaver()
	status, msg := p.run(ctx, d, sec, log)
	stopSaver()
	if ctx.Err() != nil && status != store.DeploySucceeded {
		status, msg = store.DeployFailed, "interrupted: "+context.Cause(ctx).Error()
	}
	msg = Scrub(msg, log.secrets...)
	if msg != "" {
		log.Printf("==> %s", msg)
	} else {
		log.Printf("==> Deployed %s", d.Short())
	}
	err = p.Store.FinishDeployment(wctx, id, status, msg, log.String())
	switch {
	case errors.Is(err, store.ErrNotFound): // canceled meanwhile; the log is saved
	case err != nil:
		p.Log.Error("deployment: finish", "deployment", id, "err", err)
	default:
		where := "production"
		if d.Env == store.EnvDev {
			where = "dev"
		}
		what := fmt.Sprintf("Deployment #%d of %s to %s", id, d.Short(), where)
		level, text := "info", what+" succeeded"
		switch status {
		case store.DeployBlocked:
			level, text = "warn", what+" was blocked: "+msg
		case store.DeployFailed:
			level, text = "error", what+" failed: "+msg
		case store.DeployCanceled:
			level, text = "warn", what+" was canceled"
		}
		_ = p.Store.AddProjectEvent(wctx, d.ProjectID, level, "deploy."+status, text)
	}
	p.Broker.EndLive(id)
	p.Broker.Publish(id, engine.Event{Type: engine.EventStatus})
	p.Broker.Publish(id, engine.Event{Type: engine.EventDone})
}

// phase moves the deployment on; false when it ended meanwhile (canceled).
func (p *Pipeline) phase(ctx context.Context, id int64, status, host string) bool {
	err := p.Store.SetDeploymentStatus(context.WithoutCancel(ctx), id, status, host)
	p.Broker.Publish(id, engine.Event{Type: engine.EventStatus})
	return err == nil && ctx.Err() == nil
}

func (p *Pipeline) run(ctx context.Context, d store.Deployment, sec store.DeploySecrets, log *logBuf) (string, string) {
	failed := func(format string, args ...any) (string, string) {
		return store.DeployFailed, fmt.Sprintf(format, args...)
	}
	canceled := func() (string, string) { return store.DeployCanceled, "canceled" }
	if on, err := p.Store.DeploymentsEnabled(ctx); err != nil || !on {
		return failed("deployments are turned off in Settings")
	}
	proj, err := p.Store.GetProject(ctx, d.ProjectID)
	if err != nil {
		return failed("load project: %v", err)
	}
	cfg, err := p.Store.GetDeployConfig(ctx, d.ProjectID)
	if err != nil {
		return failed("load settings: %v", err)
	}
	if !cfg.Enabled {
		return failed("deployments are turned off for this project")
	}
	// A reconcile's trial (issue #178) deploys a proposed template to dev
	// only; the project's own template and settings stay as they are.
	var trial *compose.Template
	if d.TrialTemplate != "" || d.TrialHealthURL != "" {
		if d.Env != store.EnvDev {
			return failed("a trial of a proposed container template only deploys to dev")
		}
		if d.TrialHealthURL != "" {
			cfg.DevHealthURL = d.TrialHealthURL
		}
	}
	if d.TrialTemplate != "" {
		t, err := compose.Parse([]byte(d.TrialTemplate))
		if err != nil {
			return failed("the proposed container template: %v", err)
		}
		trial, cfg = &t, store.TemplateConfig(cfg, t)
	}
	if cfg.Target != store.TargetNode {
		return failed("this project still deploys over SSH or to a cloud server, which nodes replaced: pick a prod node under Deployment settings")
	}
	nodeID := d.NodeID
	if nodeID == 0 {
		nodeID = cfg.NodeFor(d.Env)
	}
	if nodeID == 0 {
		return failed("no %s node is set: pick one under Deployment settings", d.Env)
	}
	if !NodeKind(cfg.Kind) {
		return failed("the deployment type %q cannot deploy to a node: set up the project's containers on its Docker tab", KindName(cfg.Kind))
	}
	// The container template (issue #143); a project still on an old
	// Docker type deploys with the template it converts to.
	tmpl, err := p.Store.GetContainerTemplate(ctx, d.ProjectID)
	if trial != nil {
		tmpl, err = store.ContainerTemplate{ProjectID: d.ProjectID, Spec: *trial}, nil
	}
	switch {
	case errors.Is(err, store.ErrNotFound) && cfg.Kind != store.DeployCompose:
		tmpl.Spec = compose.FromLegacy(cfg.Kind, cfg.AppPort, cfg.StaticPort, cfg.DevPort, cfg.Database, cfg.DBMajor)
	case errors.Is(err, store.ErrNotFound):
		return failed("the project has no container template: set one up on its Docker tab")
	case err != nil:
		return failed("load the container template: %v", err)
	}
	dbOn := cfg.DatabaseOn() // issue #127, the template's PostgreSQL preset since #143
	if dbOn && !ValidPostgresMajor(cfg.DBMajor) {
		return failed("PostgreSQL %d is not offered: choose a version for the managed database under Deployment settings", cfg.DBMajor)
	}
	// The checks of Save, again: the node's role or Docker may have changed.
	if err := p.Store.CheckDeployNodes(ctx, proj.Name, cfg); err != nil {
		return failed("%v", err)
	}
	node, connected, err := p.Nodes.Node(ctx, nodeID)
	switch {
	case err != nil:
		return failed("load node: %v", err)
	case node.Status != store.NodeActive:
		return failed("node %s is not approved", node.Name)
	case node.Role != d.Env:
		return failed("node %s is a %s node, not %s", node.Name, node.Role, d.Env)
	case !connected:
		return failed("node %s's agent is not connected", node.Name)
	}
	dir := store.AppDirName(cfg.DeployDir, proj.Name)
	log.Printf("==> Deploying %s (%s) of %s to %s node %s (~/apps/%s)", d.Short(), d.Branch, proj.Name, d.Env, node.Name, dir)

	if trial != nil {
		log.Printf("Trial of a proposed container template: the project's own template is unchanged")
	}

	if NeedsReview(d) {
		if !p.phase(ctx, d.ID, store.DeployReviewing, node.Name) {
			return canceled()
		}
		if status, msg := p.review(ctx, d, proj, cfg, log); status != "" {
			return status, msg
		}
	} else if d.Trigger == store.TriggerPull {
		log.Printf("==> Security review skipped: a commit pulled from the remote by automatic sync")
		_ = p.Store.RecordDeploymentReview(context.WithoutCancel(ctx), d.ID, store.ReviewSkipped,
			"Commits pushed outside Copperforge and pulled by automatic sync are deployed without a review (issue #141).", nil, store.ModelUsage{})
	} else {
		log.Printf("==> Security review skipped: a dev deployment an administrator started")
		_ = p.Store.RecordDeploymentReview(context.WithoutCancel(ctx), d.ID, store.ReviewSkipped,
			"Dev deployments started by an administrator are not reviewed.", nil, store.ModelUsage{})
	}

	if !p.phase(ctx, d.ID, store.DeployDeploying, node.Name) {
		return canceled()
	}
	// Issue #127: production's database is dumped before anything on the
	// node changes; a failed dump fails the deployment with the running
	// app untouched. Without a running database (the first deploy with
	// it) there is nothing to dump.
	if dbOn && d.Env == store.EnvProd {
		log.Printf("==> Backing up the production database before deploying (pg_dump on the node into ~/postgres/%s/dumps, the last %d kept)", dir, PreDeployKeep)
		done, err := p.Nodes.Exec(ctx, nodeID, nodeproto.AppExec{ID: execID(d.ID, "dbdump"), Script: DBBackupScript, Args: []string{dir, "predeploy"},
			Timeout: DBBackupTimeout}, log)
		switch {
		case errors.Is(err, ErrNodeDisconnected):
			return failed("the node's agent disconnected during the database backup before the deployment; nothing was deployed")
		case err != nil:
			return failed("the database backup before the deployment: %v; nothing was deployed", err)
		case done.Exit == DBNoDatabase && done.Error == "":
			log.Printf("No database runs on the node yet (the first deployment with it, or it was off): no backup before this deployment")
		case done.Exit != 0 || done.Error != "":
			return failed("the database backup before the deployment failed (exit %d)%s; nothing was deployed and the running app is untouched", done.Exit, errSuffix(done.Error))
		}
	}
	ports := portsEnv(tmpl.Spec, d.Env)
	if node.Firewall && ports != "" {
		log.Printf("==> Opening the public ports (%s) in the node's firewall", ports)
		if err := p.Nodes.Firewall(ctx, nodeID, log); err != nil {
			return failed("firewall: %v", err)
		}
	}
	data, err := p.Repos.Tarball(ctx, d.ProjectID, d.Commit)
	if err != nil {
		return failed("package %s: %v", d.Short(), err)
	}
	hasCompose, links, err := releaseFiles(data)
	if err != nil {
		return failed("read the release of %s: %v", d.Short(), err)
	}
	if bad := symlinkedMount(tmpl.Spec, links); bad != "" {
		return failed("the container template cannot deploy %s: %s, which Docker would follow outside the app directory", d.Short(), bad)
	}
	// The node runs only files compiled from the stored, validated
	// template (issue #143): the commit's own copies are a record, and a
	// hand-edited or merged-in compose file (which could mount host paths
	// or use host networking) never reaches the node.
	files, err := compose.Compile(tmpl.Spec, dir)
	if err != nil {
		return failed("compile the container template: %v", err)
	}
	switch same, err := sameComposeFiles(data, files); {
	case err != nil:
		return failed("read the release of %s: %v", d.Short(), err)
	case !hasCompose:
		log.Printf("%s has no compiled compose files (committed when the template is saved on the Docker tab): the release carries the files compiled from the current template", d.Short())
	case !same:
		log.Printf("The compose files in %s differ from the container template (edited by hand, merged in, or compiled by an older Copperforge): the release carries the files compiled from the template instead; Recompile on the Docker tab brings the branch in step", d.Short())
	}
	// The .env saved in Copperforge (issue #183), this environment's only;
	// without one, the node keeps the file made there by hand.
	envFile, err := p.Store.GetEnvFile(ctx, d.ProjectID, d.Env)
	managed := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return failed("load the %s .env: %v", d.Env, err)
	}
	var envContent *string
	if managed {
		envContent = &envFile.Content
		log.hide(dotenv.Secrets(envFile.Content))
		log.Printf("The release carries the %s .env saved on the project's .env tab", d.Env)
	}
	if data, err = withComposeFiles(data, files, envContent, time.Now()); err != nil {
		return failed("add the compose files to the release: %v", err)
	}
	rel, release := p.Nodes.OfferRelease(d.ID, nodeID, data)
	defer release()
	log.Printf("==> Sending %s (%d KiB) to the node; it unpacks and starts it as coppersmith", d.Short(), (len(data)+1023)/1024)
	var names []string
	for _, sv := range tmpl.Spec.Services {
		names = append(names, sv.Name)
	}
	log.Printf("Containers: docker compose with the services %s", strings.Join(names, ", "))
	if len(ports) > 256-len("COPPERFORGE_PORTS=") {
		return failed("the container template publishes too many ports for one deployment")
	}
	env := []string{"COPPERFORGE_COMMIT=" + d.Commit, "COPPERFORGE_ENV=" + d.Env, "COPPERFORGE_PORTS=" + ports}
	if branchRe.MatchString(d.Branch) {
		env = append(env, "COPPERFORGE_BRANCH="+d.Branch)
	}
	addrEnv, addrNote := AddressEnv(p.Store.EnvAddresses(ctx, d.ProjectID, d.Env))
	env = append(env, addrEnv...)
	log.Printf("%s", addrNote)
	if dbOn {
		env = append(env, "COPPERFORGE_DB_MAJOR="+strconv.Itoa(cfg.DBMajor))
		log.Printf("Managed database: PostgreSQL %d (%s on the node, no published port; password and backups in ~/postgres/%s)", cfg.DBMajor, DBResource(dir), dir)
	}
	done, err := p.Nodes.Exec(ctx, nodeID, nodeproto.AppExec{ID: execID(d.ID, "deploy"), Script: NodeCommandFor(cfg.Kind), Env: env,
		Dir: dir, Release: &rel, Timeout: NodeTimeout}, log)
	switch {
	case errors.Is(err, ErrNodeDisconnected):
		return failed("the node's agent disconnected during the deployment; it may still finish on the node (check the node's Logs or Shell, then redeploy)")
	case err != nil:
		return failed("the node: %v", err)
	case done.Exit != 0 || done.Error != "":
		return failed("the deployment on the node failed (exit %d)%s", done.Exit, errSuffix(done.Error))
	}
	if managed {
		if err := p.Store.MarkEnvApplied(context.WithoutCancel(ctx), d.ProjectID, d.Env, envFile.Version, nodeID); err != nil {
			p.Log.Warn("deployment: mark the .env applied", "deployment", d.ID, "err", err)
		}
	}

	if !p.phase(ctx, d.ID, store.DeployVerifying, node.Name) {
		return canceled()
	}
	log.Printf("==> Verifying the release")
	got, err := p.Nodes.Exec(ctx, nodeID, nodeproto.AppExec{ID: execID(d.ID, "verify"), Script: "cat " + ReleaseFile, Dir: dir,
		Timeout: 30, Capture: true}, io.Discard)
	if err != nil {
		return failed("read the release marker: %v", err)
	}
	if marker := strings.TrimSpace(got.Output); marker != d.Commit {
		return failed("the node reports release %q, not %s", clip(marker, 80), d.Commit)
	}
	log.Printf("Release marker matches %s", d.Short())
	if u := cfg.HealthFor(d.Env); u != "" {
		if err := p.health(ctx, u, log.Printf); err != nil {
			return failed("health check: %v", err)
		}
	}
	return store.DeploySucceeded, ""
}

// review runs (or reuses) the security review. It returns a final status
// and message when the deployment must stop, "" to go on. A completed
// review of the same commit is reused, but always judged by the current
// policy. A review that cannot be completed blocks whatever the policy;
// only "Deploy anyway" (an override) goes on without one.
func (p *Pipeline) review(ctx context.Context, d store.Deployment, proj store.Project, cfg store.DeployConfig, log *logBuf) (string, string) {
	wctx := context.WithoutCancel(ctx)
	// An agent's deploy_dev (issue #128) is reviewed even when the project
	// skips the review: an agent may act on untrusted text. So is what an
	// MCP client deploys (issue #174).
	if cfg.SkipReview && d.Trigger != store.TriggerDevAgent && d.Trigger != store.TriggerMCP {
		log.Printf("==> Security review skipped: this project deploys without a review")
		if err := p.Store.RecordDeploymentReview(wctx, d.ID, store.ReviewSkipped, "The project is set to deploy without a security review.", nil, store.ModelUsage{}); err != nil {
			return store.DeployFailed, fmt.Sprintf("save the review: %v", err)
		}
		return "", ""
	}
	override := d.Trigger == store.TriggerOverride
	var res ReviewResult
	if prev, err := p.Store.LatestReview(ctx, d.ProjectID, d.Commit); err == nil {
		log.Printf("==> Security review: reusing the review of deployment #%d for the same commit (policy: %s)", prev.ID, policyText(cfg.BlockOn))
		res = ReviewResult{Summary: prev.ReviewSummary, Findings: prev.ReviewFindings}
	} else {
		model := p.Model(ctx)
		log.Printf("==> Security review with %s (policy: %s)", model.DisplayName, policyText(cfg.BlockOn))
		tf, err := p.Repos.ReadTree(ctx, d.ProjectID, d.Commit, MaxReviewFile, MaxReviewTotal)
		if err != nil {
			return store.DeployFailed, fmt.Sprintf("read %s: %v", d.Short(), err)
		}
		skipped := 0
		for _, f := range tf.Files {
			if f.Skipped != "" {
				skipped++
			}
		}
		log.Printf("Reading %d files (%d KiB of text, %d listed without content)", len(tf.Files), tf.Total/1024, skipped)
		res, err = Review(ctx, p.LLM, ReviewRequest(model, proj, p.Store.DeploymentNote(ctx, proj.ID), tf))
		if err != nil {
			_ = p.Store.RecordDeploymentReview(wctx, d.ID, store.ReviewFailed, "The review could not be completed: "+err.Error(), nil, res.Usage)
			if ctx.Err() != nil {
				return store.DeployFailed, "interrupted"
			}
			if override {
				log.Printf("Warning: the security review could not be completed (%v); deploying anyway as confirmed", err)
				return "", ""
			}
			return store.DeployBlocked, "the security review could not be completed: " + err.Error()
		}
		if skipped > 0 {
			res.Summary = fmt.Sprintf("Coverage: %d of %d files were not read (binary, too large or over the review's size limit) and are only listed by name. ",
				skipped, len(tf.Files)) + res.Summary
		}
	}
	blocking := Blocking(res.Findings, cfg.BlockOn)
	status := store.ReviewPassed
	switch {
	case override || (cfg.BlockOn == store.BlockNone && len(res.Findings) > 0):
		status = store.ReviewIgnored
	case len(blocking) > 0:
		status = store.ReviewBlocked
	}
	if err := p.Store.RecordDeploymentReview(wctx, d.ID, status, res.Summary, res.Findings, res.Usage); err != nil {
		return store.DeployFailed, fmt.Sprintf("save the review: %v", err)
	}
	counts := map[string]int{}
	for _, f := range res.Findings {
		counts[f.Severity]++
	}
	var parts []string
	for _, s := range Severities {
		if counts[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[s], s))
		}
	}
	if len(parts) == 0 {
		parts = []string{"no findings"}
	}
	log.Printf("Review: %s", strings.Join(parts, ", "))
	switch {
	case status == store.ReviewBlocked:
		return store.DeployBlocked, fmt.Sprintf("the security review found %d issue(s) at or above %s severity; fix them and promote again, or deploy anyway", len(blocking), cfg.BlockOn)
	case override && len(blocking) > 0:
		log.Printf("Deploying anyway as confirmed: %d finding(s) at or above %s severity are recorded but not enforced", len(blocking), cfg.BlockOn)
	}
	return "", ""
}

func policyText(blockOn string) string {
	switch blockOn {
	case store.BlockNone:
		return "findings never block"
	case store.BlockMedium, store.BlockHigh, store.BlockCritical:
		return "block on " + blockOn + " or worse"
	}
	return "block on medium or worse"
}

// health GETs url until it answers 2xx or VerifyWait passes.
func (p *Pipeline) health(ctx context.Context, url string, logf func(string, ...any)) error {
	deadline := time.Now().Add(p.wait(p.VerifyWait, 2*time.Minute))
	for {
		err := p.healthOnce(ctx, url)
		if err == nil {
			logf("Health check %s answered OK", url)
			return nil
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		logf("Health check not passing yet (%v); retrying", err)
		if err := p.sleep(ctx); err != nil {
			return err
		}
	}
}

func (p *Pipeline) healthOnce(ctx context.Context, url string) error {
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Copperforge-deploy-check")
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// branchRe is a branch name that can travel as an app exec value.
var branchRe = regexp.MustCompile(`^[A-Za-z0-9._/@+,-]{1,200}$`)

// execID names an app exec of a deployment.
func execID(deploymentID int64, what string) string {
	return "dep-" + strconv.FormatInt(deploymentID, 10) + "-" + what + "-" + strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
}

func errSuffix(e string) string {
	if e == "" {
		return ""
	}
	return ": " + e
}
