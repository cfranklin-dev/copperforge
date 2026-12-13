package store

import (
	"context"
	"database/sql"
	"time"
)

// Project is a software product that workflows operate on.
type Project struct {
	ID            int64
	Name          string
	RepoURL       string
	DefaultBranch string
	Description   string
	Context       string // long-form notes injected into prompts as {{.Project.Context}}
	CreatedAt     time.Time
	UpdatedAt     time.Time

	// Git repository settings. Secrets (token, private key) are only loaded
	// by GetProjectSecrets so they never reach templates or prompts.
	GitPush      bool   // push run branches to the remote
	GitUsername  string // HTTPS user name
	GitTokenSet  bool   // an HTTPS token is stored
	SSHPublicKey string // deploy key to add on the forge
	SSHHostKey   string // pinned SSH host key

	// Claude analysis of the repository (issue #18).
	AnalysisStatus string     // "", AnalysisRunning, AnalysisDone or AnalysisFailed
	AnalysisError  string     // why the last analysis failed
	AnalyzedAt     *time.Time // when the last analysis finished

	// Spend cap at list price (issue #92): CostCapUSD per UTC day or
	// calendar month (CostCapPeriod "day" or "month"); 0 = none. Set with
	// SetProjectCostCap.
	CostCapUSD    float64
	CostCapPeriod string

	// TicketInterpreter asks portal submitters for missing information
	// before a ticket trigger starts its workflow (issue #106). Set with
	// SetProjectTicketInterpreter.
	TicketInterpreter bool
	// ScopeCheck checks tickets against the project context before their
	// workflow starts (issue #176); set with SetProjectScopeCheck.
	ScopeCheck bool

	// AutoSync (issue #141): push dev after every change, and pull and
	// deploy pushes made elsewhere via the project's push webhook. Its
	// secret is read only with ProjectSyncToken.
	AutoSync bool

	// AgentDownloads lets the Coder's and the app builder's steps download
	// files from the public internet into the repository (issue #154).
	AgentDownloads bool

	// DocsAuto updates the documentation after every merge into the default
	// branch (issues #105, #180); set with SetProjectDocsAuto.
	DocsAuto bool

	// NoMadeIn stops agents from adding the "Made in Copperforge" footer to
	// the project's web app (issue #189); set with SetProjectMadeIn.
	NoMadeIn bool

	WorkflowCount int // populated by ListProjects
}

const projectCols = `p.id, p.name, p.repo_url, p.default_branch, p.description, p.context, p.created_at, p.updated_at,
	p.git_push, p.git_username, p.git_token != '', p.ssh_public_key, p.ssh_host_key,
	p.analysis_status, p.analysis_error, p.analyzed_at, p.cost_cap_usd, p.cost_cap_period, p.ticket_interpreter, p.auto_sync, p.agent_downloads, p.scope_check, p.docs_auto, p.made_in_off`

func scanProject(sc interface{ Scan(...any) error }, extra ...any) (Project, error) {
	var p Project
	var analyzed sql.NullTime
	dest := append([]any{&p.ID, &p.Name, &p.RepoURL, &p.DefaultBranch, &p.Description, &p.Context, &p.CreatedAt, &p.UpdatedAt,
		&p.GitPush, &p.GitUsername, &p.GitTokenSet, &p.SSHPublicKey, &p.SSHHostKey,
		&p.AnalysisStatus, &p.AnalysisError, &analyzed, &p.CostCapUSD, &p.CostCapPeriod, &p.TicketInterpreter, &p.AutoSync, &p.AgentDownloads, &p.ScopeCheck, &p.DocsAuto, &p.NoMadeIn}, extra...)
	err := sc.Scan(dest...)
	p.AnalyzedAt = nullTime(analyzed)
	return p, err
}

// SetProjectMadeIn turns the "Made in Copperforge" footer instruction on or
// off for a project (issue #189).
func (s *Store) SetProjectMadeIn(ctx context.Context, id int64, on bool) error {
	return s.setProjectColumns(ctx, id, `made_in_off = ?`, boolInt(!on))
}

// SetProjectDocsAuto turns documentation runs after merges on or off.
func (s *Store) SetProjectDocsAuto(ctx context.Context, id int64, on bool) error {
	return s.setProjectColumns(ctx, id, `docs_auto = ?`, boolInt(on))
}

// ListProjects returns all projects ordered by name, with workflow counts.
func (s *Store) ListProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+projectCols+`,
		(SELECT COUNT(*) FROM workflows w WHERE w.project_id = p.id)
		FROM projects p ORDER BY p.name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var n int
		p, err := scanProject(rows, &n)
		if err != nil {
			return nil, err
		}
		p.WorkflowCount = n
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProject returns one project.
func (s *Store) GetProject(ctx context.Context, id int64) (Project, error) {
	p, err := scanProject(s.db.R.QueryRowContext(ctx, `SELECT `+projectCols+` FROM projects p WHERE p.id = ?`, id))
	return p, mapErr(err)
}

// CreateProject inserts p and returns its ID.
func (s *Store) CreateProject(ctx context.Context, p Project) (int64, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO projects
		(name, repo_url, default_branch, description, context, git_push, git_username, agent_downloads, made_in_off, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.RepoURL, p.DefaultBranch, p.Description, p.Context, boolInt(p.GitPush), p.GitUsername, boolInt(p.AgentDownloads), boolInt(p.NoMadeIn), now, now)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

// UpdateProject saves changes to an existing project.
func (s *Store) UpdateProject(ctx context.Context, p Project) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET name = ?, repo_url = ?, default_branch = ?,
		description = ?, context = ?, git_push = ?, git_username = ?, agent_downloads = ?, updated_at = ? WHERE id = ?`,
		p.Name, p.RepoURL, p.DefaultBranch, p.Description, p.Context, boolInt(p.GitPush), p.GitUsername, boolInt(p.AgentDownloads), s.now(), p.ID)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// Project spend cap periods (issue #92).
const (
	CostCapDay   = "day"
	CostCapMonth = "month"
)

// SetProjectCostCap sets a project's spend cap (0 = none) and its period.
func (s *Store) SetProjectCostCap(ctx context.Context, id int64, usd float64, period string) error {
	if period != CostCapDay {
		period = CostCapMonth
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET cost_cap_usd = ?, cost_cap_period = ?, updated_at = ? WHERE id = ?`,
		usd, period, s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// CostCapStart returns when the current cap period began: midnight UTC
// today, or the first of this month.
func CostCapStart(period string, now time.Time) time.Time {
	now = now.UTC()
	if period == CostCapDay {
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// DeleteProject removes a project and (by cascade) its workflows and runs.
func (s *Store) DeleteProject(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM projects WHERE id = ?`, id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// ProjectSecrets are the git credentials of a project.
type ProjectSecrets struct {
	Token         string
	SSHPrivateKey string
}

// GetProjectSecrets loads a project's git credentials.
func (s *Store) GetProjectSecrets(ctx context.Context, id int64) (ProjectSecrets, error) {
	var sec ProjectSecrets
	err := s.db.R.QueryRowContext(ctx, `SELECT git_token, ssh_private_key FROM projects WHERE id = ?`, id).
		Scan(&sec.Token, &sec.SSHPrivateKey)
	return sec, mapErr(err)
}

// SetProjectToken stores (or, when empty, removes) the HTTPS access token.
func (s *Store) SetProjectToken(ctx context.Context, id int64, token string) error {
	return s.setProjectColumns(ctx, id, `git_token = ?`, token)
}

// SetProjectDeployKey stores a generated SSH key pair.
func (s *Store) SetProjectDeployKey(ctx context.Context, id int64, private, public string) error {
	return s.setProjectColumns(ctx, id, `ssh_private_key = ?, ssh_public_key = ?`, private, public)
}

// SetProjectHostKey pins (or, when empty, forgets) the remote's SSH host key.
func (s *Store) SetProjectHostKey(ctx context.Context, id int64, hostKey string) error {
	return s.setProjectColumns(ctx, id, `ssh_host_key = ?`, hostKey)
}

func (s *Store) setProjectColumns(ctx context.Context, id int64, set string, args ...any) error {
	args = append(args, s.now(), id)
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET `+set+`, updated_at = ? WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	return affected(res)
}

// SetProjectAutoSync turns automatic sync with the remote on or off (issue
// #141). Turning it on gives the project a push webhook secret if it has
// none yet.
func (s *Store) SetProjectAutoSync(ctx context.Context, id int64, on bool) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET auto_sync = ?,
		sync_token = CASE WHEN ? AND sync_token = '' THEN ? ELSE sync_token END, updated_at = ? WHERE id = ?`,
		on, on, NewWebhookToken(), s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}

// ProjectSyncToken returns the secret of a project's push webhook ("" when
// it never had automatic sync). It is shown to administrators on the Git
// configuration tab and must never reach prompts, logs or events.
func (s *Store) ProjectSyncToken(ctx context.Context, id int64) (string, error) {
	var tok string
	err := s.db.R.QueryRowContext(ctx, `SELECT sync_token FROM projects WHERE id = ?`, id).Scan(&tok)
	return tok, mapErr(err)
}

// RotateProjectSyncToken replaces the push webhook secret and returns it.
func (s *Store) RotateProjectSyncToken(ctx context.Context, id int64) (string, error) {
	tok := NewWebhookToken()
	res, err := s.db.W.ExecContext(ctx, `UPDATE projects SET sync_token = ?, updated_at = ? WHERE id = ?`, tok, s.now(), id)
	if err != nil {
		return "", err
	}
	return tok, affected(res)
}
