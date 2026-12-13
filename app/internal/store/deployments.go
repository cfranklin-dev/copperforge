package store

import (
	"fmt"
	"strconv"

	"context"
	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// Deployments (issue #111): a project's dev branch (its default branch) is
// promoted to its prod branch, and every promotion deploys the prod commit
// to production when deployments are on globally (SettingDeployments) and
// for the project (DeployConfig.Enabled). Both are off by default.

// SettingDeployments turns deployments on for the whole instance ("true").
const SettingDeployments = "deployments_enabled"

// DefaultProdBranch is the prod branch of a project that never named one.
const DefaultProdBranch = "prod"

// Deployment targets.
const (
	TargetSSH          = "ssh"          // a host the administrator gave, reached as root over SSH
	TargetDigitalOcean = "digitalocean" // a droplet Copperforge creates with the API token
	TargetLinode       = "linode"       // a Linode Copperforge creates with the API token
	// TargetNode deploys to the project's prod or dev node (issue #126),
	// which replaced the SSH and cloud targets: rows still on those cannot
	// deploy until a node is picked.
	TargetNode = "node"
)

// Deployment environments (Deployment.Env, issue #126).
const (
	EnvProd = "prod" // the prod branch, on the prod node
	EnvDev  = "dev"  // the default (dev) branch, on the dev node
)

// Deployment types (DeployConfig.Kind, issue #123): what the deployment
// runs on the server after uploading the files.
const (
	DeployStatic       = "static"        // nginx installed on the server serves the deploy directory
	DeployStaticDocker = "static_docker" // an nginx container serves the deploy directory
	DeployContainer    = "container"     // the repository's Dockerfile, built and run as one container
	DeployCustom       = "custom"        // the project's own deploy command (or the default script)
	// DeployCompose runs the project's container template (issue #143):
	// docker compose files compiled from the Docker tab. It replaced
	// static_docker and container, which are migrated to templates.
	DeployCompose = "compose"
)

// Review blocking policies (DeployConfig.BlockOn): the lowest finding
// severity that blocks a deployment (BlockMedium by default, migration
// 0035). BlockNone records findings only.
const (
	BlockCritical = "critical"
	BlockHigh     = "high"
	BlockMedium   = "medium"
	BlockNone     = "none"
)

// Deployment statuses.
const (
	DeployQueued    = "queued"
	DeployReviewing = "reviewing"
	DeployDeploying = "deploying"
	DeployVerifying = "verifying"
	DeploySucceeded = "succeeded"
	DeployFailed    = "failed"
	DeployBlocked   = "blocked"
	DeployCanceled  = "canceled"
)

// Review statuses (Deployment.ReviewStatus).
const (
	ReviewPassed  = "passed"  // no finding at or above the policy's threshold
	ReviewBlocked = "blocked" // a finding at or above the threshold
	ReviewFailed  = "failed"  // the review could not be completed
	ReviewIgnored = "ignored" // findings recorded but not enforced (policy none, or deploy anyway)
	ReviewSkipped = "skipped" // the project deploys without a review (issue #121)
)

// Deployment triggers.
const (
	TriggerPromote  = "promote"  // dev was promoted to prod
	TriggerManual   = "manual"   // "Deploy prod" on the Deploy tab
	TriggerOverride = "override" // "Deploy anyway" after a blocked review
	// Dev deploys (issue #126).
	TriggerDev       = "dev"        // "Deploy to dev", or a merge an administrator made: no review
	TriggerDevMerged = "dev-merged" // a merge an unattended run made: reviewed first
	TriggerDevAgent  = "dev-agent"  // an agent's deploy_dev tool call (issue #128): reviewed first
	// TriggerPull deploys a commit pulled from the remote by automatic sync
	// (issue #141), to prod or dev: not reviewed, by the administrator's
	// decision that commits pushed outside Copperforge are trusted.
	TriggerPull = "pull"
	// TriggerMCP is a prod deploy or promotion asked for by an MCP client
	// (issue #174): always reviewed, even when the project skips reviews.
	TriggerMCP = "mcp"
)

// DeployConfig is a project's deployment settings. The private key and the
// cloud API token are never loaded into it (KeySet, TokenSet say whether
// they are stored); DeploySecrets reads them where they are used.
type DeployConfig struct {
	ProjectID     int64
	Enabled       bool
	ProdBranch    string
	Kind          string // deployment type (DeployStatic, ...; issue #123)
	Target        string
	Host          string
	Port          int
	User          string
	SSHPublicKey  string
	KeySet        bool
	HostKey       string // pinned SSH host key "host:port type base64"
	TokenSet      bool
	Region        string
	Size          string
	Image         string
	ServerID      string // cloud server Copperforge created; "" = none
	DeployDir     string
	DeployCommand string
	HealthURL     string
	StaticPort    int // public server port: the static site's, or the container's published port (production's)
	DevPort       int // the dev node's public port (issue #125); 0 = StaticPort
	AppPort       int // port the app listens on inside its container (DeployContainer)
	BlockOn       string
	SkipReview    bool // deploy without the security review (issue #121)
	// TestContainers lets agent steps with dev node tools run commands in
	// throwaway containers on the dev node (issue #165); off by default.
	TestContainers bool
	UpdatedAt      time.Time

	// Nodes (issue #126): 0 = none.
	ProdNodeID int64
	DevNodeID  int64
	DevWanted  bool // a dev deploy waits for the running deployment
	// DevParked: dev runs the same commit as prod, so its app is stopped
	// and its tunnel routes are left out (issue #162).
	DevParked bool
	// ProdOff and DevOff: an administrator turned the app off (issue #194);
	// see Off and Stopped.
	ProdOff    bool
	DevOff     bool
	DevReview  bool // ... and needs the security review
	DevAgent   bool // ... and an agent or MCP client asked for it: reviewed even with SkipReview
	ProdWanted bool // a pulled prod commit waits for the running deployment (issue #141)
	// DevHealthURL is the dev node's health check ("" = none; HealthURL
	// is production's).
	DevHealthURL string

	// Managed PostgreSQL (issue #127): Database turns it on, DBMajor is
	// its major version (0 = never chosen). It applies only to the
	// single-container type (DatabaseOn); the saved values of another type
	// are kept, unused.
	Database bool
	DBMajor  int

	// ExtraProd and ExtraDev are the template's public ports besides the
	// primary one (issue #143); kept in step by SaveContainerTemplate.
	ExtraProd []PublicPort
	ExtraDev  []PublicPort
}

// DatabaseOn reports whether the project's deployments run the managed
// PostgreSQL database: it is turned on and the type is the
// single-container one (static sites get no database).
func (c DeployConfig) DatabaseOn() bool {
	return c.Database && (c.Kind == DeployContainer || c.Kind == DeployCompose)
}

// PortsFor lists an environment's public ports: the primary one (TCP; none
// when 0) and the template's others (issue #143).
func (c DeployConfig) PortsFor(env string) []PublicPort {
	var out []PublicPort
	if p := c.PortFor(env); p > 0 {
		out = append(out, PublicPort{p, "tcp"})
	}
	if env == EnvDev {
		return append(out, c.ExtraDev...)
	}
	return append(out, c.ExtraProd...)
}

// PortFor is the public port of an environment on its node.
func (c DeployConfig) PortFor(env string) int {
	if env == EnvDev && c.DevPort > 0 {
		return c.DevPort
	}
	return c.StaticPort
}

// HealthFor is the health check URL of an environment ("" = none).
func (c DeployConfig) HealthFor(env string) string {
	if env == EnvDev {
		return c.DevHealthURL
	}
	return c.HealthURL
}

// NodeFor is the node of an environment (0 = none).
func (c DeployConfig) NodeFor(env string) int64 {
	if env == EnvDev {
		return c.DevNodeID
	}
	return c.ProdNodeID
}

// IsCloud reports whether the target is a cloud provider.
func (c DeployConfig) IsCloud() bool {
	return c.Target == TargetDigitalOcean || c.Target == TargetLinode
}

// DeploySecrets are a project's deployment credentials.
type DeploySecrets struct {
	PrivateKey string
	APIToken   string
	Env        []string // secret values of the saved .env files (issue #183)
}

func defaultDeployConfig(projectID int64) DeployConfig {
	return DeployConfig{ProjectID: projectID, ProdBranch: DefaultProdBranch, Kind: DeployStaticDocker, Target: TargetNode, Port: 22, User: "root",
		StaticPort: 80, AppPort: 8080, BlockOn: BlockMedium}
}

// DeploymentsEnabled reports whether deployments are on for the instance.
func (s *Store) DeploymentsEnabled(ctx context.Context) (bool, error) {
	v, _, err := s.GetSetting(ctx, SettingDeployments)
	return v == "true", err
}

// GetDeployConfig returns a project's deployment settings; a project that
// never configured any gets the disabled defaults.
func (s *Store) GetDeployConfig(ctx context.Context, projectID int64) (DeployConfig, error) {
	c := defaultDeployConfig(projectID)
	var extraProd, extraDev string
	err := s.db.R.QueryRowContext(ctx, `SELECT enabled, prod_branch, kind, target, host, port, ssh_user, ssh_public_key,
			ssh_private_key != '', host_key, api_token != '', region, size, image, server_id, deploy_dir,
			deploy_command, health_url, static_port, app_port, block_on, skip_review, updated_at,
			COALESCE(prod_node_id, 0), COALESCE(dev_node_id, 0), dev_wanted, dev_review, dev_agent, dev_health_url, dev_port,
			db_enabled, db_major, prod_wanted, extra_ports_prod, extra_ports_dev, dev_parked, test_containers, prod_off, dev_off
		FROM project_deployments WHERE project_id = ?`, projectID).
		Scan(&c.Enabled, &c.ProdBranch, &c.Kind, &c.Target, &c.Host, &c.Port, &c.User, &c.SSHPublicKey,
			&c.KeySet, &c.HostKey, &c.TokenSet, &c.Region, &c.Size, &c.Image, &c.ServerID, &c.DeployDir,
			&c.DeployCommand, &c.HealthURL, &c.StaticPort, &c.AppPort, &c.BlockOn, &c.SkipReview, &c.UpdatedAt,
			&c.ProdNodeID, &c.DevNodeID, &c.DevWanted, &c.DevReview, &c.DevAgent, &c.DevHealthURL, &c.DevPort,
			&c.Database, &c.DBMajor, &c.ProdWanted, &extraProd, &extraDev, &c.DevParked, &c.TestContainers, &c.ProdOff, &c.DevOff)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	c.ExtraProd, c.ExtraDev = parsePorts(extraProd), parsePorts(extraDev)
	return c, err
}

// DeploySecrets returns a project's deployment credentials. Only the
// deployment pipeline may call it.
func (s *Store) DeploySecrets(ctx context.Context, projectID int64) (DeploySecrets, error) {
	var sec DeploySecrets
	err := s.db.R.QueryRowContext(ctx, `SELECT ssh_private_key, api_token FROM project_deployments WHERE project_id = ?`, projectID).
		Scan(&sec.PrivateKey, &sec.APIToken)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return sec, err
	}
	sec.Env, err = s.envSecrets(ctx, projectID)
	return sec, err
}

// All lists the secrets for scrubbing.
func (d DeploySecrets) All() []string { return append([]string{d.APIToken, d.PrivateKey}, d.Env...) }

// upsertDeploy writes columns of a project's row, creating it with the
// defaults first. A missing project is ErrNotFound.
func (s *Store) upsertDeploy(ctx context.Context, projectID int64, set string, args ...any) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO project_deployments (project_id, updated_at)
			SELECT id, ? FROM projects WHERE id = ? ON CONFLICT (project_id) DO NOTHING`, s.now(), projectID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, projectID).Scan(&one); err != nil {
				return mapErr(err)
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE project_deployments SET `+set+`, updated_at = ? WHERE project_id = ?`,
			append(args, s.now(), projectID)...)
		return err
	})
}

// SaveDeployConfig saves a project's deployment settings, keeping the
// stored key pair, API token, pinned host key and cloud server.
func (s *Store) SaveDeployConfig(ctx context.Context, c DeployConfig) error {
	kind := c.Kind
	if kind == "" {
		kind = DeployCustom
	}
	appPort := c.AppPort
	if appPort < 1 || appPort > 65535 {
		appPort = 8080
	}
	devPort := c.DevPort
	if devPort < 0 || devPort > 65535 || devPort == c.StaticPort {
		devPort = 0
	}
	if c.Target == TargetNode {
		var name string
		if err := s.db.R.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, c.ProjectID).Scan(&name); err != nil {
			return mapErr(err)
		}
		if err := s.CheckDeployNodes(ctx, name, c); err != nil {
			return err
		}
	}
	return s.upsertDeploy(ctx, c.ProjectID, `enabled = ?, prod_branch = ?, kind = ?, target = ?, host = ?, port = ?, ssh_user = ?,
		region = ?, size = ?, image = ?, deploy_dir = ?, deploy_command = ?, health_url = ?, static_port = ?, app_port = ?, block_on = ?, skip_review = ?,
		prod_node_id = ?, dev_node_id = ?, dev_health_url = ?, dev_port = ?, db_enabled = ?, db_major = ?, test_containers = ?`,
		c.Enabled, c.ProdBranch, kind, c.Target, c.Host, c.Port, c.User, c.Region, c.Size, c.Image,
		c.DeployDir, c.DeployCommand, c.HealthURL, c.StaticPort, appPort, c.BlockOn, c.SkipReview,
		nullID(c.ProdNodeID), nullID(c.DevNodeID), c.DevHealthURL, devPort, c.Database, max(c.DBMajor, 0), c.TestContainers)
}

// SetProdWanted records (or clears) a pulled prod commit waiting for the
// running deployment to end (issue #141).
func (s *Store) SetProdWanted(ctx context.Context, projectID int64, wanted bool) error {
	return s.upsertDeploy(ctx, projectID, `prod_wanted = ?`, wanted)
}

// SetDevParked records whether dev is parked (issue #162).
func (s *Store) SetDevParked(ctx context.Context, projectID int64, parked bool) error {
	return s.upsertDeploy(ctx, projectID, `dev_parked = ?`, parked)
}

// SetDevWanted records (or clears) a dev deploy waiting for the running
// deployment; review marks one that needs the security review, agent one
// that needs it even when the project skips reviews.
func (s *Store) SetDevWanted(ctx context.Context, projectID int64, wanted, review, agent bool) error {
	return s.upsertDeploy(ctx, projectID, `dev_wanted = ?, dev_review = ?, dev_agent = ?`, wanted, review && wanted, agent && wanted)
}

// NodeApp is a project deployed to a node.
type NodeApp struct {
	ProjectID   int64
	ProjectName string
	Env         string
	Kind        string
	DeployDir   string // as saved ("" = derived from the project name)
	StaticPort  int    // the public port this app uses on this node (its environment's; 0 = none)
	Extra       []PublicPort
}

// Ports lists the app's public ports on the node (issue #143).
func (a NodeApp) Ports() []PublicPort {
	var out []PublicPort
	if a.StaticPort > 0 {
		out = append(out, PublicPort{a.StaticPort, "tcp"})
	}
	return append(out, a.Extra...)
}

// NodeApps lists the projects that deploy to a node (as prod or dev).
func (s *Store) NodeApps(ctx context.Context, nodeID int64) ([]NodeApp, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT d.project_id, p.name, COALESCE(d.prod_node_id = ?, 0), d.kind, d.deploy_dir,
			CASE WHEN d.prod_node_id = ? OR d.dev_port = 0 THEN d.static_port ELSE d.dev_port END,
			CASE WHEN d.prod_node_id = ? THEN d.extra_ports_prod ELSE d.extra_ports_dev END
		FROM project_deployments d JOIN projects p ON p.id = d.project_id
		WHERE d.target = ? AND (d.prod_node_id = ? OR d.dev_node_id = ?) ORDER BY p.name COLLATE NOCASE`, nodeID, nodeID, nodeID, TargetNode, nodeID, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeApp
	for rows.Next() {
		var a NodeApp
		var prod bool
		var extra string
		if err := rows.Scan(&a.ProjectID, &a.ProjectName, &prod, &a.Kind, &a.DeployDir, &a.StaticPort, &extra); err != nil {
			return nil, err
		}
		a.Extra = parsePorts(extra)
		a.Env = EnvDev
		if prod {
			a.Env = EnvProd
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SetDeployKey stores a generated SSH key pair; the pinned host key is
// kept (it identifies the server, not the client).
func (s *Store) SetDeployKey(ctx context.Context, projectID int64, private, public string) error {
	return s.upsertDeploy(ctx, projectID, `ssh_private_key = ?, ssh_public_key = ?`, private, public)
}

// SetDeployAPIToken stores (or, when empty, removes) the cloud API token.
func (s *Store) SetDeployAPIToken(ctx context.Context, projectID int64, token string) error {
	return s.upsertDeploy(ctx, projectID, `api_token = ?`, token)
}

// SetDeployHostKey pins (or, when empty, forgets) the target's host key.
func (s *Store) SetDeployHostKey(ctx context.Context, projectID int64, hostKey string) error {
	return s.upsertDeploy(ctx, projectID, `host_key = ?`, hostKey)
}

// SetDeployServer records the cloud server Copperforge created and its
// address (both "" to forget it; the server itself is not deleted). The
// pinned host key is cleared, since it belongs to the old address.
func (s *Store) SetDeployServer(ctx context.Context, projectID int64, serverID, host string) error {
	return s.upsertDeploy(ctx, projectID, `server_id = ?, host = ?, host_key = ''`, serverID, host)
}

// Finding is one result of a deployment's security review.
type Finding struct {
	Severity string `json:"severity"` // critical | high | medium | low | info
	Title    string `json:"title"`
	Location string `json:"location,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

// Deployment is one attempt to deploy a project's prod commit.
type Deployment struct {
	ID             int64
	ProjectID      int64
	Commit         string
	Branch         string
	Trigger        string
	Status         string
	Target         string
	Host           string
	ReviewStatus   string
	ReviewSummary  string
	ReviewFindings []Finding
	ModelUsage            // the review's model and tokens
	Env            string // EnvProd or EnvDev (issue #126)
	NodeID         int64  // the node it went to (0 = SSH/cloud, before nodes)
	Log            string
	Error          string
	Actor          string
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	// A reconcile's trial deployment to dev (issue #178) runs a proposed
	// container template (its JSON) and health check instead of the
	// project's ("" = the project's own).
	TrialTemplate  string
	TrialHealthURL string
	// TurnOn lets CreateDeployment turn an environment that is off on again
	// (issue #194): only for a redeploy a person asked for. Not stored.
	TurnOn bool
}

// Active reports whether the deployment has not ended.
func (d Deployment) Active() bool {
	switch d.Status {
	case DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying:
		return true
	}
	return false
}

// Badge is the existing status tone the deployment's badge uses.
func (d Deployment) Badge() string {
	switch d.Status {
	case DeployReviewing, DeployDeploying, DeployVerifying:
		return RunRunning
	case DeployBlocked:
		return RunAwaitingApproval
	}
	return d.Status
}

// Short is the commit's first ten characters.
func (d Deployment) Short() string {
	if len(d.Commit) > 10 {
		return d.Commit[:10]
	}
	return d.Commit
}

// Duration is how long the deployment ran (so far, while active).
func (d Deployment) Duration(now time.Time) time.Duration {
	if d.StartedAt == nil {
		return 0
	}
	end := now
	if d.FinishedAt != nil {
		end = *d.FinishedAt
	}
	return end.Sub(*d.StartedAt).Round(time.Second)
}

const deploymentCols = `id, project_id, commit_sha, branch, trigger, status, target, host, review_status,
	review_summary, review_findings, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
	log, error, actor, created_at, started_at, finished_at, env, COALESCE(node_id, 0), trial_template, trial_health_url`

// deploymentColsNoLog leaves the log (up to deploy.MaxLog each) out, for lists.
var deploymentColsNoLog = strings.Replace(deploymentCols, "log, error", "'', error", 1)

func scanDeployment(sc interface{ Scan(...any) error }) (Deployment, error) {
	var d Deployment
	var findings string
	var started, finished sql.NullTime
	err := sc.Scan(&d.ID, &d.ProjectID, &d.Commit, &d.Branch, &d.Trigger, &d.Status, &d.Target, &d.Host, &d.ReviewStatus,
		&d.ReviewSummary, &findings, &d.Model, &d.Input, &d.CacheRead, &d.CacheWrite, &d.Output,
		&d.Log, &d.Error, &d.Actor, &d.CreatedAt, &started, &finished, &d.Env, &d.NodeID, &d.TrialTemplate, &d.TrialHealthURL)
	if err != nil {
		return d, mapErr(err)
	}
	_ = json.Unmarshal([]byte(findings), &d.ReviewFindings)
	d.StartedAt, d.FinishedAt = nullTime(started), nullTime(finished)
	return d, nil
}

// CreateDeployment queues a deployment of commit and returns its ID. A
// project with an active deployment gets ErrConflict: one at a time. An
// environment that is turned off gets ErrEnvOff unless d.TurnOn is set.
func (s *Store) CreateDeployment(ctx context.Context, d Deployment) (int64, error) {
	var id int64
	actor := d.Actor
	if actor == "" {
		if a, ok := ActorFrom(ctx); ok {
			actor = a.Name
		}
	}
	err := s.tx(ctx, func(tx *sql.Tx) error {
		active, err := deploymentActive(ctx, tx, d.ProjectID)
		if err != nil {
			return err
		}
		if active {
			return ErrConflict
		}
		env := d.Env
		if env == "" {
			env = EnvProd
		}
		if err := s.admitDeployment(ctx, tx, d.ProjectID, env, d.TurnOn); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO deployments (project_id, commit_sha, branch, trigger, status, target, host, actor, created_at, env, node_id, trial_template, trial_health_url)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ProjectID, d.Commit, d.Branch, d.Trigger, DeployQueued, d.Target, d.Host, actor, s.now(), env, nullID(d.NodeID), d.TrialTemplate, d.TrialHealthURL)
		if err != nil {
			return mapErr(err)
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// NodeDeploying reports whether a deployment to a node has not ended
// (queued to verifying); its agent must not restart meanwhile (issue #131).
func (s *Store) NodeDeploying(ctx context.Context, nodeID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments WHERE node_id = ? AND status IN (?, ?, ?, ?)`,
		nodeID, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying).Scan(&n)
	return n > 0, err
}

// DeploymentActive reports whether the project has a deployment that has
// not ended (at most one; CreateDeployment enforces it).
func (s *Store) DeploymentActive(ctx context.Context, projectID int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments WHERE project_id = ? AND status IN (?, ?, ?, ?)`,
		projectID, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying).Scan(&n)
	return n > 0, err
}

// GetDeployment returns one deployment.
func (s *Store) GetDeployment(ctx context.Context, id int64) (Deployment, error) {
	return scanDeployment(s.db.R.QueryRowContext(ctx, `SELECT `+deploymentCols+` FROM deployments WHERE id = ?`, id))
}

// ListDeployments returns a project's latest deployments, newest first,
// without their logs.
func (s *Store) ListDeployments(ctx context.Context, projectID int64, limit int) ([]Deployment, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+deploymentColsNoLog+` FROM deployments WHERE project_id = ? ORDER BY id DESC LIMIT ?`,
		projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// LastDeployed returns the project's latest succeeded deployment to an
// environment (EnvProd or EnvDev), or ErrNotFound.
func (s *Store) LastDeployed(ctx context.Context, projectID int64, env string) (Deployment, error) {
	return scanDeployment(s.db.R.QueryRowContext(ctx, `SELECT `+deploymentCols+` FROM deployments
		WHERE project_id = ? AND status = ? AND env = ? ORDER BY id DESC LIMIT 1`, projectID, DeploySucceeded, env))
}

// LatestReview returns the latest deployment of the project with a
// completed review (passed, blocked or ignored) of commit, or ErrNotFound;
// a redeploy of the same commit reuses it under the current policy.
func (s *Store) LatestReview(ctx context.Context, projectID int64, commit string) (Deployment, error) {
	return scanDeployment(s.db.R.QueryRowContext(ctx, `SELECT `+deploymentCols+` FROM deployments
		WHERE project_id = ? AND commit_sha = ? AND review_status IN (?, ?, ?) ORDER BY id DESC LIMIT 1`,
		projectID, commit, ReviewPassed, ReviewBlocked, ReviewIgnored))
}

// SetDeploymentStatus moves an active deployment to a new phase (and
// records when it started). An ended deployment is left alone (a cancel
// won the race) and reported as ErrNotFound.
func (s *Store) SetDeploymentStatus(ctx context.Context, id int64, status, host string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deployments SET status = ?, host = CASE WHEN ? != '' THEN ? ELSE host END,
			started_at = COALESCE(started_at, ?)
		WHERE id = ? AND status IN (?, ?, ?, ?)`,
		status, host, host, s.now(), id, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying)
	if err != nil {
		return err
	}
	return affected(res)
}

// RecordDeploymentReview stores a deployment's security review.
func (s *Store) RecordDeploymentReview(ctx context.Context, id int64, status, summary string, findings []Finding, u ModelUsage) error {
	if findings == nil {
		findings = []Finding{}
	}
	raw, err := json.Marshal(findings)
	if err != nil {
		return err
	}
	_, err = s.db.W.ExecContext(ctx, `UPDATE deployments SET review_status = ?, review_summary = ?, review_findings = ?,
			model = ?, input_tokens = input_tokens + ?, cache_read_tokens = cache_read_tokens + ?,
			cache_write_tokens = cache_write_tokens + ?, output_tokens = output_tokens + ?
		WHERE id = ?`, status, summary, string(raw), u.Model, u.Input, u.CacheRead, u.CacheWrite, u.Output, id)
	return err
}

// SaveDeploymentLog stores the log so far (a page reload shows it).
func (s *Store) SaveDeploymentLog(ctx context.Context, id int64, log string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE deployments SET log = ? WHERE id = ?`, log, id)
	return err
}

// FinishDeployment ends an active deployment with status (succeeded,
// failed, blocked or canceled), an error message and the full log. An
// already ended deployment keeps its status (ErrNotFound) but gets the log.
func (s *Store) FinishDeployment(ctx context.Context, id int64, status, msg, log string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deployments SET status = ?, error = ?, log = ?, finished_at = ?,
			started_at = COALESCE(started_at, ?)
		WHERE id = ? AND status IN (?, ?, ?, ?)`,
		status, msg, log, s.now(), s.now(), id, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying)
	if err != nil {
		return err
	}
	if err := affected(res); err != nil {
		_ = s.SaveDeploymentLog(ctx, id, log)
		return err
	}
	return nil
}

// CancelDeployment marks an active deployment canceled; the pipeline
// notices at its next phase. Ended deployments are ErrNotFound.
func (s *Store) CancelDeployment(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deployments SET status = ?, error = ?, finished_at = ?
		WHERE id = ? AND status IN (?, ?, ?, ?)`,
		DeployCanceled, "canceled by a person", s.now(), id, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying)
	if err != nil {
		return err
	}
	return affected(res)
}

// FailActiveDeployments marks deployments a restart interrupted as failed;
// a half-finished deployment is never resumed.
func (s *Store) FailActiveDeployments(ctx context.Context, msg string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE deployments SET status = ?, error = ?, finished_at = ?
		WHERE status IN (?, ?, ?, ?)`,
		DeployFailed, msg, s.now(), DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ProjectDeploymentUsage totals the tokens of a project's deployment
// security reviews and troubleshooting sessions (issue #114) per model. Like commit summaries it is not run usage,
// so it is not part of the project's spend cap.
func (s *Store) ProjectDeploymentUsage(ctx context.Context, projectID int64) ([]ModelUsage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT model, 0, SUM(i), SUM(cr), SUM(cw), SUM(o) FROM (
			SELECT model, input_tokens AS i, cache_read_tokens AS cr, cache_write_tokens AS cw, output_tokens AS o
			FROM deployments WHERE project_id = ? AND model != ''
			UNION ALL
			SELECT model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens
			FROM deploy_troubleshoots WHERE project_id = ? AND model != ''
		) GROUP BY model HAVING SUM(i + cr + cw + o) > 0 ORDER BY model`,
		projectID, projectID)
	if err != nil {
		return nil, err
	}
	return scanUsage(rows)
}

// TestDirPrefix starts the names of test container directories under
// ~coppersmith/apps (issue #165); no deployment may use such a name.
const TestDirPrefix = "cftest."

// EnvDirPrefix starts the names of the directories a changed .env travels
// through (issue #183); no deployment may use such a name.
const EnvDirPrefix = "cfenv."

// ReservedAppDir reports whether an app directory name is kept for
// Copperforge's own directories.
func ReservedAppDir(dir string) bool {
	return strings.HasPrefix(dir, TestDirPrefix) || strings.HasPrefix(dir, EnvDirPrefix)
}

// AppDirName is the directory under ~coppersmith/apps a project deploys to
// on a node (issue #126): the saved deploy directory when it is a valid
// name (and not a reserved one), else one derived from the project
// name (which has no dots, so it never is one).
func AppDirName(deployDir, projectName string) string {
	if nodeproto.ValidAppDir(deployDir) && !ReservedAppDir(deployDir) {
		return deployDir
	}
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(projectName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if b.Len() > 0 && !dash {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "app"
	}
	return name
}

// NodeAssignError says why a project cannot deploy to a node; Field names
// the settings field it concerns.
type NodeAssignError struct{ Field, Msg string }

func (e *NodeAssignError) Error() string { return e.Msg }

// CheckDeployNodes checks a node-target configuration: each picked node
// exists, has the role of its environment (so a dev deploy, which is not
// always reviewed, never replaces production) and Docker on, and no other
// project on the same node uses the same app directory or public port.
func (s *Store) CheckDeployNodes(ctx context.Context, projectName string, c DeployConfig) error {
	if c.Target != TargetNode {
		return nil
	}
	dir := AppDirName(c.DeployDir, projectName)
	for _, pick := range []struct {
		env, field string
		id         int64
	}{{EnvProd, "prod_node", c.ProdNodeID}, {EnvDev, "dev_node", c.DevNodeID}} {
		if pick.id == 0 {
			continue
		}
		n, err := s.GetNode(ctx, pick.id)
		if errors.Is(err, ErrNotFound) {
			return &NodeAssignError{pick.field, "That node no longer exists."}
		}
		if err != nil {
			return err
		}
		switch {
		case n.Role != pick.env:
			return &NodeAssignError{pick.field, fmt.Sprintf("Node %s is a %s node; pick a %s node.", n.Name, n.Role, pick.env)}
		case !n.Docker:
			return &NodeAssignError{pick.field, fmt.Sprintf("Node %s has Docker turned off; turn it on in the node's Settings.", n.Name)}
		}
		// The node's SSH ports are never free (issue #164).
		for _, port := range c.PortsFor(pick.env) {
			if port.Proto == "tcp" && slices.Contains(NodeSSHPorts(n), port.Port) {
				field := "static_port"
				if pick.env == EnvDev && c.DevPort > 0 {
					field = "dev_port"
				}
				return &NodeAssignError{field, fmt.Sprintf("Port %d is the SSH port of node %s; choose another public port.", port.Port, n.Name)}
			}
		}
		apps, err := s.NodeApps(ctx, pick.id)
		if err != nil {
			return err
		}
		for _, a := range apps {
			if a.ProjectID == c.ProjectID {
				continue
			}
			if AppDirName(a.DeployDir, a.ProjectName) == dir {
				return &NodeAssignError{"deploy_dir", fmt.Sprintf("Project %s already deploys to ~/apps/%s on node %s; choose another app directory.", a.ProjectName, dir, n.Name)}
			}
			theirs := map[PublicPort]bool{}
			for _, p := range a.Ports() {
				theirs[p] = true
			}
			for _, port := range c.PortsFor(pick.env) {
				if !theirs[port] {
					continue
				}
				field := "static_port"
				if pick.env == EnvDev && c.DevPort > 0 {
					field = "dev_port"
				}
				return &NodeAssignError{field, fmt.Sprintf("Project %s already uses port %d on node %s; choose another public port.", a.ProjectName, port.Port, n.Name)}
			}
		}
	}
	return nil
}

// NodeSSHPorts returns the SSH ports a node reported (22 when it reported
// none), which no app may publish (issue #164).
func NodeSSHPorts(n Node) []int {
	var f struct {
		SSHPorts []int `json:"ssh_ports"`
	}
	if json.Unmarshal([]byte(n.Facts), &f) != nil || len(f.SSHPorts) == 0 {
		return []int{22}
	}
	return f.SSHPorts
}

// NodePortProblem says why a TCP port is not available for projectID's app
// on a node (issue #164): the node's SSH port, or another project's public
// port there. It returns "" when the port is free as far as Copperforge
// knows (the deployment still checks the node itself).
func (s *Store) NodePortProblem(ctx context.Context, nodeID int64, port int, projectID int64) (string, error) {
	n, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if slices.Contains(NodeSSHPorts(n), port) {
		return fmt.Sprintf("Port %d is the SSH port of node %s; choose another.", port, n.Name), nil
	}
	apps, err := s.NodeApps(ctx, nodeID)
	if err != nil {
		return "", err
	}
	for _, a := range apps {
		if a.ProjectID == projectID {
			continue
		}
		for _, p := range a.Ports() {
			if p.Port == port && p.Proto == "tcp" {
				return fmt.Sprintf("Port %d is not available on node %s: project %s uses it. Choose another, or pick a random one.", port, n.Name, a.ProjectName), nil
			}
		}
	}
	return "", nil
}

// DeploymentNote describes a project's deployment to nodes for the prompts
// of its agents and features (issue #126): the type, app directory, ports,
// health checks and the prod and dev nodes, inside the base prompt's
// <deployment> convention. It is "" when the project does not deploy to a
// node (no node picked, or settings from before nodes).
func (s *Store) DeploymentNote(ctx context.Context, projectID int64) string {
	c, err := s.GetDeployConfig(ctx, projectID)
	if err != nil || c.Target != TargetNode || (c.ProdNodeID == 0 && c.DevNodeID == 0) {
		return ""
	}
	p, err := s.GetProject(ctx, projectID)
	if err != nil {
		return ""
	}
	nodeName := func(id int64) string {
		if n, err := s.GetNode(ctx, id); err == nil {
			return n.Name
		}
		return fmt.Sprintf("#%d", id)
	}
	var b strings.Builder
	on, _ := s.DeploymentsEnabled(ctx)
	state := "on"
	switch {
	case !on:
		state = "off for this Copperforge instance (the settings below still describe the target)"
	case !c.Enabled:
		state = "off for this project (the settings below still describe the target)"
	}
	fmt.Fprintf(&b, "This project deploys to Copperforge nodes (see the section on deploying to nodes). Deployments are %s.\n", state)
	tmpl, terr := s.GetContainerTemplate(ctx, projectID)
	switch {
	case terr == nil:
		b.WriteString(templateNote(tmpl.Spec, AppDirName(c.DeployDir, p.Name)))
	case c.Kind == DeployContainer:
		fmt.Fprintf(&b, "Deployment type: one container built from the root Dockerfile; the app listens on port %d inside the container, published on public port %d (prod) and %d (dev); a persistent volume is mounted at /data.\n", c.AppPort, c.StaticPort, c.PortFor(EnvDev))
	case c.Kind == DeployStaticDocker:
		fmt.Fprintf(&b, "Deployment type: static site; nginx serves the repository root (index.html) on public port %d (prod) and %d (dev).\n", c.StaticPort, c.PortFor(EnvDev))
	default:
		b.WriteString("Deployment type: one that nodes cannot run yet; an administrator must choose the static site or one-container type.\n")
	}
	if c.DatabaseOn() {
		fmt.Fprintf(&b, "Database: a managed PostgreSQL %d per environment (its own on the prod node and on the dev node), reachable only by the app's container on a private Docker network as host db, port 5432, user and database app; the container's environment has DATABASE_URL, PGHOST, PGPORT, PGUSER, PGPASSWORD, PGDATABASE and PGSSLMODE, which override the same names in .env. The password exists only on the nodes.\n", c.DBMajor)
	}
	fmt.Fprintf(&b, "App directory on the nodes: ~coppersmith/apps/%s\n", AppDirName(c.DeployDir, p.Name))
	addrs := map[string][]AppURL{}
	for _, e := range s.ProjectAddresses(ctx, projectID) {
		addrs[e.Env] = e.URLs
	}
	if c.ProdNodeID != 0 {
		fmt.Fprintf(&b, "Prod: branch %s on node %s", c.ProdBranch, nodeName(c.ProdNodeID))
		b.WriteString(addressNote(addrs[EnvProd]))
		b.WriteString(c.stoppedNote(EnvProd))
		if u := noteURL(c.HealthURL); u != "" {
			fmt.Fprintf(&b, "; health check %s", u)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Prod: no prod node picked yet.\n")
	}
	if c.DevNodeID != 0 {
		fmt.Fprintf(&b, "Dev: branch %s on node %s, deployed after every change of that branch", p.DefaultBranch, nodeName(c.DevNodeID))
		b.WriteString(addressNote(addrs[EnvDev]))
		b.WriteString(c.stoppedNote(EnvDev))
		if u := noteURL(c.DevHealthURL); u != "" {
			fmt.Fprintf(&b, "; health check %s", u)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Environment variables: dev and prod are separate deployments with their own addresses and variable sets (the template's dev and prod values above, each environment's own .env, which an administrator edits on the project's .env tab). Every container also gets %s (dev or prod), %s (the environment's main address) and %s (every address's host, comma-separated), set at each deployment. Never hard-code a hostname, URL, origin or allowed-hosts list; read them from these variables. Test against dev, and give every new per-environment setting a value for both dev and prod.\n",
		compose.EnvNameVar, compose.PublicURLVar, compose.HostnamesVar)
	return strings.TrimSpace(b.String())
}

// templateNote describes a container template (issue #143) for prompts.
func templateNote(t compose.Template, dir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Containers: docker compose, compiled by Copperforge from the project's container template (Docker tab) into %s, %s and %s; agents cannot edit those files (they are overwritten) but can propose a template change with the propose_container_template tool, which an administrator accepts or rejects. Services:\n", compose.BaseFile, compose.DevFile, compose.ProdFile)
	for _, sv := range t.Services {
		fmt.Fprintf(&b, "- %s (container %s): ", sv.Name, compose.Resource(dir, sv.Name))
		if sv.Source == compose.SourceBuild {
			fmt.Fprintf(&b, "built from %s/%s", sv.Context, sv.Dockerfile)
		} else {
			fmt.Fprintf(&b, "image %s", sv.Image)
		}
		var ports []string
		for _, p := range sv.Ports {
			if p.Public {
				ports = append(ports, fmt.Sprintf("%d/%s public on %d (prod) and %d (dev)", p.Container, p.Proto(), p.Prod, p.HostPort(compose.ScopeDev)))
			} else {
				ports = append(ports, fmt.Sprintf("%d/%s private", p.Container, p.Proto()))
			}
		}
		if len(ports) > 0 {
			b.WriteString("; ports " + strings.Join(ports, ", "))
		}
		for _, m := range sv.Mounts {
			switch m.Kind {
			case compose.MountVolume:
				fmt.Fprintf(&b, "; kept volume %s at %s", m.Source, m.Target)
			case compose.MountTmpfs:
				fmt.Fprintf(&b, "; tmpfs at %s", m.Target)
			case compose.MountRepo:
				fmt.Fprintf(&b, "; repository path %s read-only at %s", m.Source, m.Target)
			}
		}
		b.WriteString("; variables " + envNote(sv.Env))
		if sv.EnvFile && !sv.Database {
			b.WriteString("; environment from the app directory's .env")
		}
		if sv.Database {
			b.WriteString("; uses the managed database")
		}
		b.WriteString("\n")
	}
	b.WriteString("Services reach each other by service name on the project's private networks; everything outside a kept volume is replaced on every deployment.\n")
	return b.String()
}

// envNote lists a service's template variables per environment (issue
// #169): the values are in the committed compose files, so not secret.
func envNote(vars []compose.EnvVar) string {
	var parts []string
	for _, scope := range []string{compose.ScopeAll, compose.ScopeDev, compose.ScopeProd} {
		var kv []string
		for _, e := range vars {
			if e.Scope == scope || (scope == compose.ScopeAll && e.Scope == "") {
				v := e.Value
				if len(v) > 80 {
					v = v[:80] + "..."
				}
				kv = append(kv, e.Key+"="+strconv.Quote(v))
			}
		}
		if len(kv) == 0 {
			kv = []string{"none"}
		}
		parts = append(parts, scope+": "+strings.Join(kv, ", "))
	}
	return "(" + strings.Join(parts, "; ") + ")"
}

// addressNote lists an environment's addresses for the note.
func addressNote(urls []AppURL) string {
	if len(urls) == 0 {
		return "; no address known yet"
	}
	var out []string
	for _, u := range urls {
		out = append(out, u.URL)
	}
	return "; addresses " + strings.Join(out, ", ")
}

// stoppedNote says when an environment's app is stopped on purpose, so an
// agent does not take it for a fault.
func (c DeployConfig) stoppedNote(env string) string {
	switch {
	case c.Off(env):
		return "; turned off by an administrator: nothing answers there and nothing is deployed to it until they turn it on"
	case c.Stopped(env):
		return "; stopped while it matches prod, until the next dev deployment"
	}
	return ""
}

// noteURL is a health check URL for prompts: without its query and
// fragment, which may carry a token.
func noteURL(u string) string {
	u, _, _ = strings.Cut(u, "#")
	u, _, _ = strings.Cut(u, "?")
	return u
}
