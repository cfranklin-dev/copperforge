package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/compose"
)

// Container templates (issue #143, package compose): a project's services,
// storage, networks and ports, compiled into docker compose files. Saving
// one moves the project to the compose deployment kind and keeps the
// deployment settings' port and database columns in step with it, so the
// node checks, the firewall, tunnels and the managed database's backups
// keep reading them there.

// ContainerTemplate is a project's stored template.
type ContainerTemplate struct {
	ProjectID      int64
	Spec           compose.Template
	CompiledCommit string // the commit that last wrote the compose files ("" = never)
	CompileError   string // why the last compile or commit failed ("" = it did not)
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// GetContainerTemplate returns a project's template (ErrNotFound: none).
func (s *Store) GetContainerTemplate(ctx context.Context, projectID int64) (ContainerTemplate, error) {
	t := ContainerTemplate{ProjectID: projectID}
	var spec string
	err := s.db.R.QueryRowContext(ctx, `SELECT spec, compiled_commit, compile_error, created_at, updated_at
		FROM container_templates WHERE project_id = ?`, projectID).Scan(&spec, &t.CompiledCommit, &t.CompileError, &t.CreatedAt, &t.UpdatedAt)
	if err != nil {
		return t, mapErr(err)
	}
	if t.Spec, err = compose.Parse([]byte(spec)); err != nil {
		return t, fmt.Errorf("stored template of project %d: %w", projectID, err)
	}
	return t, nil
}

// HasContainerTemplate reports whether a project has a template.
func (s *Store) HasContainerTemplate(ctx context.Context, projectID int64) bool {
	var one int
	return s.db.R.QueryRowContext(ctx, `SELECT 1 FROM container_templates WHERE project_id = ?`, projectID).Scan(&one) == nil
}

// TemplateConfig is cfg with the columns a template drives set from t:
// the compose kind, the primary public port (static_port / dev_port; 0 =
// none), the primary container port, the other public ports and the
// managed database.
func TemplateConfig(cfg DeployConfig, t compose.Template) DeployConfig {
	cfg.Kind = DeployCompose
	cfg.StaticPort, cfg.DevPort = 0, 0
	if _, p, ok := t.Primary(); ok {
		cfg.StaticPort, cfg.AppPort = p.Prod, p.Container
		if p.Dev > 0 && p.Dev != p.Prod {
			cfg.DevPort = p.Dev
		}
	}
	cfg.ExtraProd, cfg.ExtraDev = extraPorts(t, EnvProd), extraPorts(t, EnvDev)
	cfg.Database = t.Postgres > 0
	if t.Postgres > 0 {
		cfg.DBMajor = t.Postgres
	}
	return cfg
}

func extraPorts(t compose.Template, env string) []PublicPort {
	var out []PublicPort
	for _, p := range t.Published(env) {
		if !p.Primary {
			out = append(out, PublicPort{Port: p.Port, Proto: p.Proto})
		}
	}
	return out
}

// SaveContainerTemplate cleans and validates t, checks its ports against
// the other projects on the project's nodes (NodeAssignError), stores it
// and moves the project's deployment settings to it (TemplateConfig). It
// returns the cleaned template. Invalid templates wrap compose.ErrInvalid.
func (s *Store) SaveContainerTemplate(ctx context.Context, projectID int64, t compose.Template) (compose.Template, error) {
	t, err := compose.Clean(t)
	if err != nil {
		return t, err
	}
	var name string
	if err := s.db.R.QueryRowContext(ctx, `SELECT name FROM projects WHERE id = ?`, projectID).Scan(&name); err != nil {
		return t, mapErr(err)
	}
	cfg, err := s.GetDeployConfig(ctx, projectID)
	if err != nil {
		return t, err
	}
	cfg = TemplateConfig(cfg, t)
	if err := s.CheckDeployNodes(ctx, name, cfg); err != nil {
		return t, err
	}
	now := s.now()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO container_templates (project_id, spec, created_at, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (project_id) DO UPDATE SET spec = excluded.spec, updated_at = excluded.updated_at`, projectID, t.JSON(), now, now); err != nil {
			return mapErr(err)
		}
		return syncTemplateConfig(ctx, tx, cfg, now)
	})
	return t, err
}

// syncTemplateConfig writes the template-driven deployment columns.
func syncTemplateConfig(ctx context.Context, tx *sql.Tx, c DeployConfig, now time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_deployments (project_id, updated_at) VALUES (?, ?)
		ON CONFLICT (project_id) DO NOTHING`, c.ProjectID, now); err != nil {
		return mapErr(err)
	}
	_, err := tx.ExecContext(ctx, `UPDATE project_deployments SET kind = ?, static_port = ?, dev_port = ?, app_port = ?,
			extra_ports_prod = ?, extra_ports_dev = ?, db_enabled = ?, db_major = ?, updated_at = ? WHERE project_id = ?`,
		DeployCompose, c.StaticPort, c.DevPort, max(c.AppPort, 1), formatPorts(c.ExtraProd), formatPorts(c.ExtraDev),
		c.Database, max(c.DBMajor, 0), now, c.ProjectID)
	return err
}

// MigrateLegacyTemplate gives a project still on the static_docker or
// container type the template with the same behaviour (compose.FromLegacy)
// without the node checks (nothing changes on the nodes: same ports, same
// volume) and reports whether it did. Projects with a template or another
// type are left alone.
func (s *Store) MigrateLegacyTemplate(ctx context.Context, projectID int64) (bool, error) {
	if s.HasContainerTemplate(ctx, projectID) {
		return false, nil
	}
	cfg, err := s.GetDeployConfig(ctx, projectID)
	if err != nil {
		return false, err
	}
	if cfg.Kind != DeployContainer && cfg.Kind != DeployStaticDocker {
		return false, nil
	}
	t := compose.FromLegacy(cfg.Kind, cfg.AppPort, cfg.StaticPort, cfg.DevPort, cfg.Database, cfg.DBMajor)
	now := s.now()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO container_templates (project_id, spec, created_at, updated_at) VALUES (?, ?, ?, ?)`,
			projectID, t.JSON(), now, now); err != nil {
			return mapErr(err)
		}
		return syncTemplateConfig(ctx, tx, TemplateConfig(cfg, t), now)
	})
	return err == nil, err
}

// LegacyTemplateProjects lists the projects still on the static_docker or
// container type without a template.
func (s *Store) LegacyTemplateProjects(ctx context.Context) ([]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT d.project_id FROM project_deployments d
		WHERE d.kind IN (?, ?) AND NOT EXISTS (SELECT 1 FROM container_templates t WHERE t.project_id = d.project_id)
		ORDER BY d.project_id`, DeployContainer, DeployStaticDocker)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// SetTemplateCompiled records the outcome of compiling and committing a
// project's template: the commit (kept when "") and the error ("" = none).
func (s *Store) SetTemplateCompiled(ctx context.Context, projectID int64, commit, compileErr string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE container_templates SET compiled_commit = CASE WHEN ? = '' THEN compiled_commit ELSE ? END,
		compile_error = ? WHERE project_id = ?`, commit, commit, compileErr, projectID)
	if err != nil {
		return err
	}
	return affected(res)
}

// PublicPort is a public port of an app on its node.
type PublicPort struct {
	Port  int
	Proto string // tcp or udp
}

func (p PublicPort) String() string { return strconv.Itoa(p.Port) + "/" + p.Proto }

func formatPorts(ps []PublicPort) string {
	var out []string
	for _, p := range ps {
		out = append(out, p.String())
	}
	return strings.Join(out, ",")
}

func parsePorts(v string) []PublicPort {
	var out []PublicPort
	for _, e := range strings.Split(v, ",") {
		port, proto, _ := strings.Cut(strings.TrimSpace(e), "/")
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || (proto != "tcp" && proto != "udp") {
			continue
		}
		out = append(out, PublicPort{n, proto})
	}
	return out
}

// Template proposal sources and statuses.
const (
	ProposalFromRun       = "run"
	ProposalFromAutofill  = "autofill"
	ProposalFromReconcile = "reconcile" // the reconcile's analysis (issue #178)

	ProposalPending  = "pending"
	ProposalAccepted = "accepted"
	ProposalRejected = "rejected"
)

// MaxPendingProposals bounds a project's pending template proposals.
const MaxPendingProposals = 20

// ErrTooManyProposals is returned when a project has MaxPendingProposals
// waiting.
var ErrTooManyProposals = errors.New("too many template proposals are waiting: accept or reject some on the Docker tab")

// TemplateProposal is a proposed template (issue #143).
type TemplateProposal struct {
	ID        int64
	ProjectID int64
	RunID     int64 // 0 = none (or deleted)
	Source    string
	Summary   string
	Spec      compose.Template
	SpecError string // the stored spec no longer parses (shown, cannot be accepted)
	Status    string
	DecidedBy string
	CreatedAt time.Time
	DecidedAt *time.Time
}

// CreateTemplateProposal stores a pending proposal; its template must be
// valid (compose.ErrInvalid otherwise).
func (s *Store) CreateTemplateProposal(ctx context.Context, p TemplateProposal) (int64, error) {
	spec, err := compose.Clean(p.Spec)
	if err != nil {
		return 0, err
	}
	summary := strings.TrimSpace(p.Summary)
	if len(summary) > compose.MaxSummary {
		summary = summary[:compose.MaxSummary]
	}
	var id int64
	err = s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM template_proposals WHERE project_id = ? AND status = ?`,
			p.ProjectID, ProposalPending).Scan(&n); err != nil {
			return err
		}
		if n >= MaxPendingProposals {
			return ErrTooManyProposals
		}
		return mapErr(tx.QueryRowContext(ctx, `INSERT INTO template_proposals (project_id, run_id, source, summary, spec, created_at)
			VALUES (?, ?, ?, ?, ?, ?) RETURNING id`, p.ProjectID, nullID(p.RunID), p.Source, summary, spec.JSON(), s.now()).Scan(&id))
	})
	return id, err
}

const proposalCols = `id, project_id, COALESCE(run_id, 0), source, summary, spec, status, decided_by, created_at, decided_at`

func scanProposal(sc interface{ Scan(...any) error }) (TemplateProposal, error) {
	var p TemplateProposal
	var spec string
	var decided sql.NullTime
	if err := sc.Scan(&p.ID, &p.ProjectID, &p.RunID, &p.Source, &p.Summary, &spec, &p.Status, &p.DecidedBy, &p.CreatedAt, &decided); err != nil {
		return p, err
	}
	p.DecidedAt = nullTime(decided)
	var err error
	if p.Spec, err = compose.Parse([]byte(spec)); err != nil {
		p.SpecError = err.Error()
	}
	return p, nil
}

// ListTemplateProposals returns a project's proposals, pending first, then
// newest first, at most limit.
func (s *Store) ListTemplateProposals(ctx context.Context, projectID int64, limit int) ([]TemplateProposal, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+proposalCols+` FROM template_proposals WHERE project_id = ?
		ORDER BY status = ? DESC, id DESC LIMIT ?`, projectID, ProposalPending, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TemplateProposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetTemplateProposal returns one proposal of a project.
func (s *Store) GetTemplateProposal(ctx context.Context, projectID, id int64) (TemplateProposal, error) {
	p, err := scanProposal(s.db.R.QueryRowContext(ctx, `SELECT `+proposalCols+` FROM template_proposals WHERE id = ? AND project_id = ?`, id, projectID))
	return p, mapErr(err)
}

// DecideTemplateProposal marks a pending proposal accepted or rejected,
// with the actor of ctx; a decided one is ErrConflict.
func (s *Store) DecideTemplateProposal(ctx context.Context, projectID, id int64, status string) error {
	if status != ProposalAccepted && status != ProposalRejected {
		return fmt.Errorf("invalid proposal status %q", status)
	}
	_, by := actorArgs(ctx)
	res, err := s.db.W.ExecContext(ctx, `UPDATE template_proposals SET status = ?, decided_by = ?, decided_at = ?
		WHERE id = ? AND project_id = ? AND status = ?`, status, by, s.now(), id, projectID, ProposalPending)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetTemplateProposal(ctx, projectID, id); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}
