package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/deploy"
	"copperforge/internal/engine"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Deployments (issue #111). The project's default branch is its dev
// branch; "Promote dev to prod" on the Deploy tab merges it into the prod
// branch (pushing prod when the project allows pushing), and, when
// deployments are on in Settings and for the project, deploys the new prod
// commit to the prod node: a Claude Fable security review, the node's agent
// unpacking and starting it as coppersmith, and a verification (package
// deploy, issue #126). Dev deploys go to the dev node after every move of
// the dev branch (devAfterMerge) or from "Deploy to dev". Deployments run in the
// background under chatCtx, one per project, stream their log on their own
// broker (s.deployBroker) and are failed, never resumed, after a restart.
//
// The SSH private key and cloud API token stored before nodes replaced
// those targets stay secrets like the git token: never shown, read only by
// the pipeline to scrub them from logs and errors (store.DeploySecrets).

// deployJobs tracks running deployments so a person can cancel one.
type deployJobs struct {
	mu      sync.Mutex
	cancels map[int64]context.CancelFunc
}

func (j *deployJobs) add(id int64, cancel context.CancelFunc) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.cancels == nil {
		j.cancels = map[int64]context.CancelFunc{}
	}
	j.cancels[id] = cancel
}

func (j *deployJobs) done(id int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	delete(j.cancels, id)
}

func (j *deployJobs) cancel(id int64) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if c := j.cancels[id]; c != nil {
		c()
	}
}

// deployTimeout bounds one deployment (review included).
const deployTimeout = 45 * time.Minute

// newDeployer builds the deployment pipeline over the node hub and the
// real HTTP client; tests replace the runner with fakes.
func (s *Server) newDeployer() *deploy.Pipeline {
	return &deploy.Pipeline{
		Store: s.store,
		Repos: s.repos.Manager(),
		LLM:   s.llm,
		Model: func(ctx context.Context) llm.Model { return llm.Lookup(s.catalog(ctx), deploy.ReviewModel) },
		TroubleshootModel: func(ctx context.Context) llm.Model {
			return llm.Lookup(s.catalog(ctx), deploy.TroubleshootModel)
		},
		Fallbacks: s.fallbacksEnabled,
		Nodes:     deployNodes{s},
		HTTP:      &http.Client{Timeout: 20 * time.Second},
		Broker:    s.deployBroker,
		Log:       s.log.With("component", "deploy"),
	}
}

// deploymentsOn reports whether deployments are on globally and for cfg.
func (s *Server) deploymentsOn(ctx context.Context, cfg store.DeployConfig) bool {
	on, err := s.store.DeploymentsEnabled(ctx)
	return err == nil && on && cfg.Enabled
}

// startDeployment queues a deployment of commit to an environment's node
// and runs it in the background. store.ErrConflict means one is already
// active. When it ends, a dev deploy that waited for it starts, and agent
// updates that waited for it are offered.
func (s *Server) startDeployment(ctx context.Context, p store.Project, cfg store.DeployConfig, commit, trigger, env string) (int64, error) {
	return s.startDeploymentOf(ctx, p, cfg, commit, "", trigger, env)
}

// startDeploymentOf is startDeployment recording the branch the commit
// came from ("" = the environment's branch); the import wizard's
// verification deploys a run branch's commit to dev (issue #170).
func (s *Server) startDeploymentOf(ctx context.Context, p store.Project, cfg store.DeployConfig, commit, fromBranch, trigger, env string) (int64, error) {
	return s.startDeploymentWith(ctx, p, cfg, store.Deployment{Commit: commit, Branch: fromBranch, Trigger: trigger, Env: env})
}

// startDeploymentWith starts the deployment d describes: its commit,
// trigger and environment, and optionally the branch and a reconcile's
// trial template and health URL (issue #178). With d.TurnOn an environment
// that is turned off comes back on (issue #194); without it, store.ErrEnvOff.
func (s *Server) startDeploymentWith(ctx context.Context, p store.Project, cfg store.DeployConfig, d store.Deployment) (int64, error) {
	commit, trigger, env := d.Commit, d.Trigger, d.Env
	if !s.deploymentsOn(ctx, cfg) {
		return 0, errors.New("deployments are turned off")
	}
	if viaMCP(ctx) && (trigger == store.TriggerPromote || trigger == store.TriggerManual) {
		trigger = store.TriggerMCP // always reviewed (issue #174)
	}
	nodeID := cfg.NodeFor(env)
	if cfg.Target == store.TargetNode && nodeID == 0 {
		return 0, errDeployNodeUnset
	}
	branch, where := cfg.ProdBranch, "production"
	if env == store.EnvDev {
		branch, where = p.DefaultBranch, "dev"
	}
	if d.Branch != "" {
		branch = d.Branch
	}
	host := ""
	if n, err := s.store.GetNode(ctx, nodeID); err == nil {
		host = n.Name
	}
	wasOff := d.TurnOn && cfg.Off(env)
	id, err := s.store.CreateDeployment(ctx, store.Deployment{ProjectID: p.ID, TurnOn: d.TurnOn, Commit: commit, Branch: branch,
		Trigger: trigger, Target: cfg.Target, Host: host, Env: env, NodeID: nodeID,
		TrialTemplate: d.TrialTemplate, TrialHealthURL: d.TrialHealthURL})
	if err != nil {
		return 0, err
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.started",
		fmt.Sprintf("Deployment #%d of %s (%s) to %s started (%s)", id, shortSHA(commit), branch, where, trigger))
	dctx, cancel := context.WithTimeout(s.chatCtx, deployTimeout)
	s.deploys.add(id, cancel)
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		defer cancel()
		defer s.deploys.done(id)
		// A running nightly database backup of the project finishes first
		// (issue #127); the deployment stays queued meanwhile.
		if s.dbLocks.lock(dctx, p.ID) {
			defer s.dbLocks.unlock(p.ID)
		}
		bg := context.WithoutCancel(ctx)
		wasParked := env == store.EnvDev && s.unparkDev(bg, p.ID) // issue #162
		if wasOff {                                               // issue #194: the routes come back before the health check
			s.appTurnedOn(bg, p.ID, env, nodeID, fmt.Sprintf("Deployment #%d turns %s on again", id, env))
		}
		s.deployer.Run(dctx, id)
		if d, err := s.store.GetDeployment(bg, id); err == nil {
			switch {
			case env == store.EnvProd && d.Status == store.DeploySucceeded:
				s.parkDevIfSame(bg, p, d) // issue #162: dev == prod stops dev
			case wasParked && d.Status != store.DeploySucceeded:
				s.reparkDev(bg, p, d) // the app is still stopped
			}
		}
		s.checkHealthSoon()
		s.startWantedDevDeploy(context.WithoutCancel(ctx), p.ID)
		s.startWantedProdDeploy(context.WithoutCancel(ctx), p.ID) // pulled prod commits (issue #141)
		// Agent updates wait for deployments (nodeBusy); offer any that waited.
		s.nodeHub.OfferUpdates(context.WithoutCancel(s.chatCtx))
	}()
	return id, nil
}

// devDeploy deploys the dev branch's tip to the dev node. review says the
// deployment needs the security review (an unattended merge started it).
// When another deployment runs, it is remembered and starts when that ends.
func (s *Server) devDeploy(ctx context.Context, projectID int64, review bool) (int64, error) {
	trigger := store.TriggerDev
	if review {
		trigger = store.TriggerDevMerged
	}
	// An MCP client's merge or deploy is an agent's, whoever's token it
	// uses: always reviewed (issue #174).
	if viaMCP(ctx) {
		trigger = store.TriggerDevAgent
	}
	return s.devDeployAs(ctx, projectID, trigger)
}

// redeployDev is devDeploy for a person who asked for this deployment: it
// also turns dev on when it is off (issue #194), except for an MCP client:
// that stays an administrator's decision on the web pages.
func (s *Server) redeployDev(ctx context.Context, projectID int64) (int64, error) {
	trigger := store.TriggerDev
	if viaMCP(ctx) {
		trigger = store.TriggerDevAgent
	}
	return s.deployDevTip(ctx, projectID, trigger, !viaMCP(ctx))
}

// devDeployAs is devDeploy with the deployment's trigger, which decides
// whether it is reviewed (deploy.NeedsReview).
func (s *Server) devDeployAs(ctx context.Context, projectID int64, trigger string) (int64, error) {
	return s.deployDevTip(ctx, projectID, trigger, false)
}

func (s *Server) deployDevTip(ctx context.Context, projectID int64, trigger string, turnOn bool) (int64, error) {
	review := trigger == store.TriggerDevMerged || trigger == store.TriggerDevAgent // a waiting deploy keeps its review
	p, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		return 0, err
	}
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil {
		return 0, err
	}
	if cfg.DevNodeID == 0 || cfg.Target != store.TargetNode || !s.deploymentsOn(ctx, cfg) {
		return 0, errDeployNodeUnset
	}
	if cfg.DevOff && !turnOn {
		return 0, store.ErrEnvOff
	}
	// Waits for the repository lock: this runs after merges and pulls,
	// when a page or the context refresh may hold it for a moment, and
	// giving up (ErrBusy) would silently drop the deployment.
	st, err := s.repos.ProdStatusWait(ctx, projectID, cfg.ProdBranch)
	if err != nil {
		return 0, err
	}
	if st.DevTip == "" {
		return 0, errors.New(p.DefaultBranch + " has no commits yet")
	}
	id, err := s.startDeploymentWith(ctx, p, cfg, store.Deployment{Commit: st.DevTip, Trigger: trigger, Env: store.EnvDev, TurnOn: turnOn})
	if errors.Is(err, store.ErrConflict) && cfg.DevOff {
		// A waiting deployment starts as an automatic one, which an
		// environment that is off refuses.
		return 0, errors.New("another deployment is running, and dev is turned off; try again when it ends")
	}
	if errors.Is(err, store.ErrConflict) {
		_ = s.store.SetDevWanted(ctx, projectID, true, review || cfg.DevReview, trigger == store.TriggerDevAgent || cfg.DevAgent)
		_ = s.store.AddProjectEvent(ctx, projectID, "info", "deploy.dev_waiting", "A dev deployment waits for the running deployment to end")
	}
	return id, err
}

// startWantedDevDeploy starts a dev deploy that waited for a deployment.
func (s *Server) startWantedDevDeploy(ctx context.Context, projectID int64) {
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil || !cfg.DevWanted {
		return
	}
	_ = s.store.SetDevWanted(ctx, projectID, false, false, false)
	trigger := store.TriggerDev
	switch {
	case cfg.DevAgent:
		trigger = store.TriggerDevAgent
	case cfg.DevReview:
		trigger = store.TriggerDevMerged
	}
	if _, err := s.devDeployAs(ctx, projectID, trigger); err != nil && !errors.Is(err, store.ErrConflict) {
		_ = s.store.AddProjectEvent(ctx, projectID, "warn", "deploy.dev_failed", "The waiting dev deployment could not start: "+err.Error())
	}
}

// devAfterMerge deploys the dev branch after it moved (issue #126). A merge
// made by an unattended run (no actor: ticket triggers, webhooks,
// schedules, the engine) is reviewed first; one an administrator made is
// not. It returns a note for the merge's message ("" when nothing starts).
func (s *Server) devAfterMerge(ctx context.Context, projectID int64) string {
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil || cfg.DevNodeID == 0 || cfg.Target != store.TargetNode || !s.deploymentsOn(ctx, cfg) {
		return ""
	}
	if cfg.DevOff { // issue #194: it stays off until a person turns it on
		return "Dev is turned off, so it was not deployed."
	}
	_, attended := store.ActorFrom(ctx)
	_, err = s.devDeploy(context.WithoutCancel(ctx), projectID, !attended)
	switch {
	case errors.Is(err, store.ErrConflict):
		return "A dev deployment starts when the running deployment ends."
	case err != nil:
		_ = s.store.AddProjectEvent(context.WithoutCancel(ctx), projectID, "warn", "deploy.dev_failed", "The dev deployment could not start: "+err.Error())
		return ""
	}
	return "Deploying it to the dev node."
}

// deployTab is the Deploy tab.
type deployTab struct {
	Global  bool // deployments on in Settings
	Config  store.DeployConfig
	Dir     string // the app directory name used on the nodes
	Prod    gitrepo.ProdStatus
	ProdErr string
	// ProdConflict lists the files prod changed differently from dev, which
	// stop Promote until they are resolved (issue #166).
	ProdConflict    []string
	ProdConflictErr string            // why the conflict check failed
	Deployed        *store.Deployment // latest succeeded to production
	DevDeployed     *store.Deployment // latest succeeded to the dev node
	ProdPower       bool              // prod can be turned off or on (issue #194)
	DevPower        bool              // and dev
	Locked          bool              // being imported or reconciled
	ProdNode        string            // the prod node's name ("" = none)
	DevNode         string            // the dev node's name ("" = none)
	ProdTunnels     []string          // Cloudflare tunnel hostnames of the prod app (issue #142)
	DevTunnels      []string          // and of the dev app
	ProdNodes       []deployNodeOption
	DevNodes        []deployNodeOption
	Legacy          bool // still on an SSH or cloud target
	Active          *store.Deployment
	History         []store.Deployment
	Form            formData // the settings form (values and errors)
	CanReview       bool     // an API key is set (also needed by the autofill)
	ReviewModel     string
	// Autofill is the deployment settings autofill's state (issue #115).
	Autofill      *autofillState
	AutofillModel string
	Remote        bool
	AllowPush     bool
	Editing       bool // the form was re-rendered for a type change (keep it open)
	Now           time.Time
	// DB is the managed database of each environment with a node, when it
	// is on (issue #127).
	DB []dbEnvView
}

// PostgresVersions are the managed database's versions (issue #127).
func (t deployTab) PostgresVersions() []int { return deploy.PostgresVersions }

// NewestPostgres is the newest version offered.
func (t deployTab) NewestPostgres() int { return deploy.NewestPostgres() }

// DefaultPostgres is the version preselected for a new database.
func (t deployTab) DefaultPostgres() int { return deploy.DefaultPostgres }

// DBName names the app's database container, network and volume on the
// nodes.
func (t deployTab) DBName() string { return deploy.DBResource(t.Dir) }

// DBState is the app's database folder on the nodes (in coppersmith's
// home).
func (t deployTab) DBState() string { return deploy.DBState(t.Dir) }

// NightlyKeep and PreDeployKeep are how many dumps the nodes keep.
func (t deployTab) NightlyKeep() int { return deploy.NightlyKeep }

// PreDeployKeep is how many pre-deploy dumps the prod node keeps.
func (t deployTab) PreDeployKeep() int { return deploy.PreDeployKeep }

// NightlyHour is the UTC hour the nightly backups start at.
func (t deployTab) NightlyHour() string { return fmt.Sprintf("%02d:00", deploy.NightlyBackupHour) }

// DumpWait is how long a dump made for download waits.
func (t deployTab) DumpWait() string { return fmt.Sprintf("%d minutes", int(dbDumpTTL.Minutes())) }

// KindUnavailable reports a saved type nodes cannot run (static, custom).
func (t deployTab) KindUnavailable() bool { return !deploy.NodeKind(t.Config.Kind) }

// DevBehind reports whether the dev branch has a commit not on the dev node.
func (t deployTab) DevBehind() bool {
	return t.Prod.DevTip != "" && (t.DevDeployed == nil || t.DevDeployed.Commit != t.Prod.DevTip)
}

// ConfigKind is the saved deployment type's name.
func (t deployTab) ConfigKind() string { return deploy.KindName(t.Config.Kind) }

// On reports whether a promotion deploys.
func (t deployTab) On() bool { return t.Global && t.Config.Enabled }

// ProdBehind reports whether prod has a commit that is not in production.
func (t deployTab) ProdBehind() bool {
	return t.Prod.ProdTip != "" && (t.Deployed == nil || t.Deployed.Commit != t.Prod.ProdTip)
}

const deployHistory = 25

func (s *Server) loadDeployTab(ctx context.Context, p store.Project, form *formData) (deployTab, error) {
	t := deployTab{Now: time.Now()}
	var err error
	if t.Global, err = s.store.DeploymentsEnabled(ctx); err != nil {
		return t, err
	}
	if t.Config, err = s.store.GetDeployConfig(ctx, p.ID); err != nil {
		return t, err
	}
	t.Dir = store.AppDirName(t.Config.DeployDir, p.Name)
	t.Legacy = t.Config.Target != store.TargetNode
	t.Remote, t.AllowPush = p.RepoURL != "", p.GitPush
	if t.ProdNodes, err = s.deployNodeOptions(ctx, store.NodeProd); err != nil {
		return t, err
	}
	if t.DevNodes, err = s.deployNodeOptions(ctx, store.NodeDev); err != nil {
		return t, err
	}
	for _, o := range append(append([]deployNodeOption(nil), t.ProdNodes...), t.DevNodes...) {
		switch o.ID {
		case t.Config.ProdNodeID:
			t.ProdNode = o.Name
		case t.Config.DevNodeID:
			t.DevNode = o.Name
		}
	}
	if routes, err := s.store.ProjectRoutes(ctx, p.ID); err == nil {
		for _, r := range routes {
			switch {
			case r.Env == store.EnvProd && r.NodeID == t.Config.ProdNodeID:
				t.ProdTunnels = append(t.ProdTunnels, r.Hostname)
			case r.Env == store.EnvDev && r.NodeID == t.Config.DevNodeID:
				t.DevTunnels = append(t.DevTunnels, r.Hostname)
			}
		}
	}
	if t.Prod, err = s.repos.ProdStatus(ctx, p.ID, t.Config.ProdBranch); err != nil {
		t.ProdErr = err.Error()
	} else if t.Prod.ProdTip != "" && t.Prod.Ahead > 0 {
		t.ProdConflict, t.ProdConflictErr = s.prodConflictPaths(ctx, p.ID, t.Config.ProdBranch)
	}
	if d, err := s.store.LastDeployed(ctx, p.ID, store.EnvProd); err == nil {
		t.Deployed = &d
	} else if !errors.Is(err, store.ErrNotFound) {
		return t, err
	}
	if d, err := s.store.LastDeployed(ctx, p.ID, store.EnvDev); err == nil {
		t.DevDeployed = &d
	} else if !errors.Is(err, store.ErrNotFound) {
		return t, err
	}
	if t.Global && t.Config.Enabled && !t.Legacy {
		t.ProdPower = t.Deployed != nil && t.Config.ProdNodeID != 0 && t.Deployed.NodeID == t.Config.ProdNodeID
		t.DevPower = t.DevDeployed != nil && t.Config.DevNodeID != 0 && t.DevDeployed.NodeID == t.Config.DevNodeID
	}
	t.Locked = s.store.ImportLocked(ctx, p.ID)
	if t.History, err = s.store.ListDeployments(ctx, p.ID, deployHistory); err != nil {
		return t, err
	}
	for i := range t.History {
		if t.History[i].Active() {
			t.Active = &t.History[i]
			break
		}
	}
	key, _ := s.APIKey(ctx)
	t.CanReview = key != ""
	t.ReviewModel = llm.Lookup(s.catalog(ctx), deploy.ReviewModel).DisplayName
	t.AutofillModel = analyze.ModelName
	if form != nil {
		t.Form = *form
	} else {
		t.Form = deployForm(t.Config, t.Dir)
	}
	if t.DB, err = s.dbViews(ctx, p, t); err != nil {
		return t, err
	}
	return t, nil
}

// deployForm fills the settings form from saved settings.
func deployForm(c store.DeployConfig, dir string) formData {
	// The type, ports and database are the container template's (issue
	// #143, Docker tab).
	v := map[string][]string{
		"prod_branch": {c.ProdBranch}, "deploy_dir": {dir}, "health_url": {c.HealthURL}, "dev_health_url": {c.DevHealthURL}, "block_on": {c.BlockOn},
		"prod_node": {itoa64(c.ProdNodeID)}, "dev_node": {itoa64(c.DevNodeID)},
	}
	if c.Enabled {
		v["enabled"] = []string{"on"}
	}
	if c.SkipReview {
		v["skip_review"] = []string{"on"}
	}
	if c.TestContainers {
		v["test_containers"] = []string{"on"}
	}
	return formData{Values: v, Errors: formErrors{}}
}

func (s *Server) handleProjectDeploy(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok {
		return
	}
	var err error
	if d.Deploy, err = s.loadDeployTab(r.Context(), d.Project, nil); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.applyDeployAutofill(r.Context(), d.Project, &d.Deploy)
	s.renderProjectTab(w, r, d)
}

func deployURL(id int64) string { return "/projects/" + itoa64(id) + "/deploy" }

// handleDeploySave saves the deployment settings. Saving moves a project
// still on an SSH or cloud target to nodes (those settings and secrets stay
// stored, unused).
func (s *Server) handleDeploySave(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	f := newForm(r)
	c := deployFromForm(f, p, cfg)
	if !f.Errors.any() {
		err = s.store.SaveDeployConfig(ctx, c)
		var ae *store.NodeAssignError
		switch {
		case errors.As(err, &ae):
			if ae.Field == "static_port" || ae.Field == "dev_port" {
				ae.Field = "prod_node" // the ports are on the Docker tab
				ae.Msg += " Change the port on the Docker tab, or pick another node."
			}
			f.Errors[ae.Field] = ae.Msg
		case err != nil:
			s.storeError(w, r, err)
			return
		}
	}
	if !f.Errors.any() {
		// A project without a container template gets the one of its
		// deployment type (issue #143).
		if _, err := s.store.MigrateLegacyTemplate(ctx, p.ID); err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	if f.Errors.any() {
		if d.Deploy, err = s.loadDeployTab(ctx, p, &f); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.renderProjectTabStatus(w, r, d, http.StatusUnprocessableEntity)
		return
	}
	state := "off"
	if c.Enabled {
		state = "on"
	}
	dbNote := ""
	switch {
	case c.DatabaseOn():
		dbNote = fmt.Sprintf(", managed PostgreSQL %d", c.DBMajor)
	case cfg.DatabaseOn():
		dbNote = ", managed database turned off (its data is kept)"
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.settings",
		fmt.Sprintf("Deployment settings saved (deployments %s, prod node #%d, dev node #%d, prod branch %s, block on %s%s%s%s)", state, c.ProdNodeID, c.DevNodeID, c.ProdBranch, c.BlockOn, map[bool]string{true: ", security review skipped"}[c.SkipReview], dbNote,
			map[bool]string{true: ", agent test containers on the dev node allowed"}[c.TestContainers]))
	go s.tunnelsAfterDeploySave(p.ID) // routes follow the apps (issue #142)
	s.setFlash(w, r, "ok", "Deployment settings saved.")
	s.redirect(w, r, deployURL(p.ID))
}

// overlayDeployForm puts posted form values over the saved settings' form,
// so fields a re-render newly reveals take their saved values. The
// checkboxes come from the post alone (an unticked box is not sent), and
// the CSRF token is dropped.
func overlayDeployForm(saved formData, posted url.Values) formData {
	v := url.Values{}
	for k, vals := range saved.Values {
		v[k] = append([]string(nil), vals...)
	}
	v.Del("enabled")
	v.Del("skip_review")
	v.Del("test_containers")
	for k, vals := range posted {
		switch k {
		case "api_token", "clear_token", "csrf_token", "confirm":
			continue
		}
		v[k] = append([]string(nil), vals...)
	}
	return formData{Values: v, Errors: formErrors{}}
}

// deployFromForm reads and checks the deployment settings form on top of
// the saved settings cfg; problems go to f.Errors. Save and the autofill
// (issue #115) both use it. The project moves to the node target (issue
// #126); the node pickers are checked by the store on Save.
func deployFromForm(f formData, p store.Project, cfg store.DeployConfig) store.DeployConfig {
	c := cfg
	c.Target = store.TargetNode
	c.Enabled = f.checked("enabled")
	c.SkipReview = f.checked("skip_review")
	c.TestContainers = f.checked("test_containers")
	c.ProdBranch = f.text("prod_branch", "Prod branch", true, 100)
	if _, bad := f.Errors["prod_branch"]; !bad {
		if err := gitrepo.ValidProdBranch(c.ProdBranch, p.DefaultBranch); err != nil {
			f.Errors["prod_branch"] = err.Error() + "."
		}
	}
	// The type, ports and database come from the container template
	// (issue #143, Docker tab); the saved values stay.
	for _, k := range []string{"prod_node", "dev_node"} {
		id, err := strconv.ParseInt(strings.TrimSpace(f.Get(k)), 10, 64)
		if err != nil || id < 0 {
			id = 0
		}
		if k == "prod_node" {
			c.ProdNodeID = id
		} else {
			c.DevNodeID = id
		}
	}
	if c.Enabled && c.ProdNodeID == 0 && c.DevNodeID == 0 {
		f.Errors["prod_node"] = "Pick the node to deploy to."
	}
	dir := f.text("deploy_dir", "App directory", false, 63)
	switch {
	case dir == "" || dir == store.AppDirName("", p.Name):
		c.DeployDir = "" // follow the project name
	case !nodeproto.ValidAppDir(dir):
		f.Errors["deploy_dir"] = "Use lowercase letters, digits, dots, dashes and underscores (at most 63), starting with a letter or digit."
	case deploy.ReservedAppDir(dir):
		f.Errors["deploy_dir"] = "Names starting with " + store.TestDirPrefix + " or " + store.EnvDirPrefix + " are kept for test containers and .env changes."
	default:
		c.DeployDir = dir
	}
	c.HealthURL = f.text("health_url", "Health check URL", false, 500)
	if err := deploy.ValidHealthURL(c.HealthURL); err != nil {
		f.Errors["health_url"] = err.Error() + "."
	}
	c.DevHealthURL = f.text("dev_health_url", "Dev health check URL", false, 500)
	if err := deploy.ValidHealthURL(c.DevHealthURL); err != nil {
		f.Errors["dev_health_url"] = err.Error() + "."
	}
	c.BlockOn = f.text("block_on", "Blocking policy", true, 20)
	if !deploy.ValidBlockOn(c.BlockOn) {
		f.Errors["block_on"] = "Choose a blocking policy."
	}
	return c
}

// confirmed checks confirm=yes; without it the person is sent back.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, what string) bool {
	if r.PostFormValue("confirm") == "yes" {
		return true
	}
	s.errorPage(w, r, http.StatusBadRequest, what+" needs confirmation: use the button on the project page.")
	return false
}

// handleDeployPromote merges dev into prod after a person confirmed it,
// and deploys the new prod commit when deployments are on.
func (s *Server) handleDeployPromote(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok || !s.confirmed(w, r, "Promoting") {
		return
	}
	ctx := r.Context()
	p := d.Project
	back := "/projects/" + itoa64(p.ID) + "/branches" // Promote is on the Branches tab (issue #139)
	// An unfinished import (issue #170) holds prod back.
	if s.store.ImportLocked(ctx, p.ID) {
		s.setFlash(w, r, "error", "This project is still being imported: confirm the import before promoting to prod.")
		s.redirect(w, r, back)
		return
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	res, err := s.repos.Promote(ctx, p.ID, cfg.ProdBranch)
	var conflict *gitrepo.ConflictError
	var marker *gitrepo.MarkerError
	switch {
	case errors.Is(err, gitrepo.ErrNothingToPromote):
		s.setFlash(w, r, "ok", cfg.ProdBranch+" already has every commit of "+p.DefaultBranch+".")
		s.redirect(w, r, back)
		return
	case errors.Is(err, gitrepo.ErrNoDevCommit):
		s.setFlash(w, r, "error", p.DefaultBranch+" has no commits yet.")
		s.redirect(w, r, back)
		return
	case errors.As(err, &conflict):
		s.setFlash(w, r, "error", "Could not promote: "+conflict.Error()+". "+cfg.ProdBranch+" has changes of its own that conflict with "+p.DefaultBranch+": resolve them from the Dev and prod card below, then promote again.")
		s.redirect(w, r, back)
		return
	case errors.As(err, &marker):
		s.setFlash(w, r, "error", "Could not promote: "+marker.Error()+".")
		s.redirect(w, r, back)
		return
	case err != nil:
		s.setFlash(w, r, "error", "Promoting failed: "+err.Error())
		s.redirect(w, r, back)
		return
	}
	msg := fmt.Sprintf("Promoted %s to %s (%s).", p.DefaultBranch, cfg.ProdBranch, shortSHA(res.Commit))
	if res.Pushed {
		msg += " Pushed " + cfg.ProdBranch + " to the remote."
	}
	if res.Warning != "" {
		msg += " Warning: " + res.Warning
	}
	if !s.deploymentsOn(ctx, cfg) {
		s.setFlash(w, r, "ok", msg+" Deployments are off, so nothing was deployed.")
		s.redirect(w, r, back)
		return
	}
	id, err := s.startDeployment(ctx, p, cfg, res.Commit, store.TriggerPromote, store.EnvProd)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "warn", msg+" Another deployment is still running; deploy prod again when it has finished.")
		s.redirect(w, r, back)
	case errors.Is(err, store.ErrEnvOff):
		s.setFlash(w, r, "warn", msg+" "+prodOffNote)
		s.redirect(w, r, back)
	case err != nil:
		s.setFlash(w, r, "error", msg+" Starting the deployment failed: "+err.Error())
		s.redirect(w, r, back)
	default:
		s.setFlash(w, r, "ok", msg+" Deploying it now.")
		s.redirect(w, r, "/deployments/"+itoa64(id))
	}
}

// handleDeployRun deploys the current prod tip again (after a failure, or
// once deployments were turned on).
func (s *Server) handleDeployRun(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok || !s.confirmed(w, r, "Deploying") {
		return
	}
	ctx := r.Context()
	p := d.Project
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	st, err := s.repos.ProdStatus(ctx, p.ID, cfg.ProdBranch)
	switch {
	case err != nil:
		s.setFlash(w, r, "warn", "Could not read "+cfg.ProdBranch+": "+err.Error())
	case st.ProdTip == "":
		s.setFlash(w, r, "error", cfg.ProdBranch+" does not exist yet: promote "+p.DefaultBranch+" first.")
	case !s.deploymentsOn(ctx, cfg):
		s.setFlash(w, r, "error", "Deployments are turned off.")
	default:
		id, err := s.startDeploymentWith(ctx, p, cfg, store.Deployment{Commit: st.ProdTip, Trigger: store.TriggerManual, Env: store.EnvProd, TurnOn: !viaMCP(ctx)})
		if errors.Is(err, store.ErrConflict) {
			s.setFlash(w, r, "warn", "A deployment is already running.")
			break
		} else if err != nil {
			s.setFlash(w, r, "error", "Starting the deployment failed: "+err.Error())
			break
		}
		s.redirect(w, r, "/deployments/"+itoa64(id))
		return
	}
	s.redirect(w, r, deployURL(p.ID))
}

// handleDeployDev deploys the dev branch's tip to the dev node (issue
// #126), without the security review: an administrator asked for it.
func (s *Server) handleDeployDev(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok || !s.confirmed(w, r, "Deploying to dev") {
		return
	}
	id, err := s.redeployDev(r.Context(), d.Project.ID)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "warn", "A deployment is running; the dev deployment starts when it ends.")
	case errors.Is(err, errDeployNodeUnset):
		s.setFlash(w, r, "error", "Pick a dev node under Deployment settings, and turn deployments on.")
	case err != nil:
		s.setFlash(w, r, "error", "Starting the dev deployment failed: "+err.Error())
	default:
		s.redirect(w, r, "/deployments/"+itoa64(id))
		return
	}
	s.redirect(w, r, deployURL(d.Project.ID))
}

// handleDeployGone answers the SSH key, host key and cloud server actions
// that nodes replaced (issue #126).
func (s *Server) handleDeployGone(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusGone, "Projects deploy to nodes now: SSH keys and cloud servers are no longer managed here. Pick a node under Deployment settings.")
}

// deploymentView is the deployment page.
type deploymentView struct {
	D       store.Deployment
	Project store.Project
	Live    string // the log streamed so far, while active
	Now     time.Time
	Trouble troubleshootView // Claude's troubleshooting (issue #114)
	URLs    []projectURL     // where the app it deployed answers (issue #167)
}

// Counts lists the findings per severity for the summary line.
func (v deploymentView) Counts() []string {
	n := map[string]int{}
	for _, f := range v.D.ReviewFindings {
		n[f.Severity]++
	}
	var out []string
	for _, s := range deploy.Severities {
		if n[s] > 0 {
			out = append(out, fmt.Sprintf("%d %s", n[s], s))
		}
	}
	return out
}

func (s *Server) loadDeployment(w http.ResponseWriter, r *http.Request) (deploymentView, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return deploymentView{}, false
	}
	d, err := s.store.GetDeployment(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return deploymentView{}, false
	}
	p, err := s.store.GetProject(r.Context(), d.ProjectID)
	if err != nil {
		s.storeError(w, r, err)
		return deploymentView{}, false
	}
	v := deploymentView{D: d, Project: p, Live: d.Log, Now: time.Now(), URLs: s.deploymentURLs(r.Context(), d)}
	if d.Active() {
		if _, text, ok := s.deployBroker.Live(id); ok && len(text) >= len(d.Log) {
			v.Live = text
		}
	}
	return v, true
}

func (s *Server) handleDeployment(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	if err := s.withTroubleshoot(r.Context(), &v); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "deployment", "projects", fmt.Sprintf("Deployment #%d · %s", v.D.ID, v.Project.Name), v)
}

// handleDeploymentPanel re-renders the status panel (on each status event).
func (s *Server) handleDeploymentPanel(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	s.fragment(w, r, http.StatusOK, "deployment", "deployment-panel", v)
}

func (s *Server) handleDeploymentEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	d, err := s.store.GetDeployment(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.streamBroker(w, r, s.deployBroker, id, d.Active(), func(ctx context.Context) bool {
		cur, err := s.store.GetDeployment(ctx, id)
		return err == nil && cur.Active()
	})
}

func (s *Server) handleDeploymentCancel(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	back := "/deployments/" + itoa64(v.D.ID)
	if err := s.store.CancelDeployment(r.Context(), v.D.ID); err != nil {
		s.setFlash(w, r, "warn", "The deployment has already ended.")
		s.redirect(w, r, back)
		return
	}
	s.deploys.cancel(v.D.ID)
	s.deployBroker.Publish(v.D.ID, engine.Event{Type: engine.EventStatus})
	_ = s.store.AddProjectEvent(r.Context(), v.D.ProjectID, "warn", "deploy.canceled", fmt.Sprintf("Deployment #%d canceled", v.D.ID))
	s.setFlash(w, r, "ok", "Deployment canceled. A command already running on the server may still finish there.")
	s.redirect(w, r, back)
}

// handleDeploymentOverride deploys a blocked deployment's commit anyway,
// after a person confirmed it; the findings are recorded as ignored.
func (s *Server) handleDeploymentOverride(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadDeployment(w, r)
	if !ok {
		return
	}
	back := "/deployments/" + itoa64(v.D.ID)
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Deploying anyway needs confirmation: use the button on the deployment page.")
		return
	}
	if v.D.Status != store.DeployBlocked {
		s.setFlash(w, r, "error", "Only a blocked deployment can be deployed anyway.")
		s.redirect(w, r, back)
		return
	}
	ctx := r.Context()
	cfg, err := s.store.GetDeployConfig(ctx, v.Project.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	// Never roll an environment back to an old blocked commit.
	env, branch := v.D.Env, cfg.ProdBranch
	if env == store.EnvDev {
		branch = v.Project.DefaultBranch
	} else {
		env = store.EnvProd
	}
	st, err := s.repos.ProdStatus(ctx, v.Project.ID, cfg.ProdBranch)
	tip := st.ProdTip
	if env == store.EnvDev {
		tip = st.DevTip
	}
	if err != nil || tip != v.D.Commit {
		s.setFlash(w, r, "error", "Only the current "+branch+" commit can be deployed anyway; "+v.D.Short()+" is no longer its tip.")
		s.redirect(w, r, back)
		return
	}
	id, err := s.startDeploymentWith(ctx, v.Project, cfg, store.Deployment{Commit: v.D.Commit, Trigger: store.TriggerOverride, Env: env, TurnOn: true})
	switch {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "warn", "A deployment is already running.")
	case err != nil:
		s.setFlash(w, r, "error", "Starting the deployment failed: "+err.Error())
	default:
		_ = s.store.AddProjectEvent(ctx, v.Project.ID, "warn", "deploy.override",
			fmt.Sprintf("Deployment #%d deploys %s despite the blocked review of #%d", id, shortSHA(v.D.Commit), v.D.ID))
		back = "/deployments/" + itoa64(id)
	}
	s.redirect(w, r, back)
}

// handleDeploySettingsSave turns deployments on or off for the instance.
func (s *Server) handleDeploySettingsSave(w http.ResponseWriter, r *http.Request) {
	on := r.PostFormValue("enabled") == "on"
	v := "false"
	if on {
		v = "true"
	}
	if err := s.store.SetSetting(r.Context(), store.SettingDeployments, v); err != nil {
		s.serverError(w, r, err)
		return
	}
	state := "off"
	if on {
		state = "on"
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "settings.deployments", "Deployments turned "+state)
	s.setFlash(w, r, "ok", "Deployments turned "+state+".")
	s.redirect(w, r, "/settings#deployments")
}
