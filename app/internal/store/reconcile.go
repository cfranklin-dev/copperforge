package store

import (
	"context"
	"database/sql"
	"errors"

	"copperforge/internal/compose"
)

// Project reconcile (issue #178): an existing project is reworked until it
// fits Copperforge. It shares the import's state (ProjectImport, phases
// analyzing to review, then done) and its lock. Unlike an import, nothing
// about the live project changes before the administrator accepts it: the
// container template is a proposal, and its trial deployments to dev carry
// it themselves (Deployment.TrialTemplate).

// TriggerReconcile is the trigger of a Reconcile workflow run.
const TriggerReconcile = "reconcile"

// Kinds of a ProjectImport.
const (
	KindImport    = "import"
	KindReconcile = "reconcile"
)

// Scopes of a reconcile.
const (
	ReconcileMinimal = "minimal" // only what Copperforge needs
	ReconcileFull    = "full"    // also reorganize the repository
)

// States of a reconcile's two parts, the code and the container template.
const (
	PartOpen     = ""         // not decided yet
	PartNone     = "none"     // nothing to decide
	PartAccepted = "accepted" // merged, or saved as the project's template
	PartRejected = "rejected"
)

// Reconcile reports whether i is a reconcile rather than an import.
func (i ProjectImport) Reconcile() bool { return i.Kind == KindReconcile }

// StartReconcile locks a project in a new reconcile, in phase analyzing,
// replacing its finished import or reconcile. ErrConflict means the
// project is still being imported or reconciled.
func (s *Store) StartReconcile(ctx context.Context, projectID int64, scope, notes string) error {
	if scope != ReconcileFull {
		scope = ReconcileMinimal
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var locked bool
		err := tx.QueryRowContext(ctx, `SELECT locked FROM project_imports WHERE project_id = ?`, projectID).Scan(&locked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if locked {
			return ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM project_imports WHERE project_id = ?`, projectID); err != nil {
			return err
		}
		now := s.now()
		_, err = tx.ExecContext(ctx, `INSERT INTO project_imports (project_id, kind, phase, scope, notes, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			projectID, KindReconcile, ImportAnalyzing, scope, notes, now, now)
		return mapErr(err)
	})
}

// ReconcileLocked reports whether the project is locked by a reconcile.
func (s *Store) ReconcileLocked(ctx context.Context, projectID int64) bool {
	i, err := s.GetImport(ctx, projectID)
	return err == nil && i.Locked && i.Reconcile()
}

// ReconcileRunProposal returns the newest pending template proposal the
// reconcile's current run made, which only the administrator can adopt
// (ErrNotFound: none).
func (s *Store) ReconcileRunProposal(ctx context.Context, i ProjectImport) (TemplateProposal, error) {
	p, err := scanProposal(s.db.R.QueryRowContext(ctx, `SELECT `+proposalCols+` FROM template_proposals
		WHERE project_id = ? AND run_id = ? AND status = ? AND id <> ? ORDER BY id DESC LIMIT 1`, i.ProjectID, i.RunID, ProposalPending, i.ProposalID))
	return p, mapErr(err)
}

// OnTrial reports whether the project's newest dev deployment since the
// reconcile started, ended or not, is of a run branch rather than of the
// dev branch.
func (s *Store) OnTrial(ctx context.Context, i ProjectImport, devBranch string) (bool, error) {
	var branch string
	err := s.db.R.QueryRowContext(ctx, `SELECT branch FROM deployments WHERE project_id = ? AND env = ? AND created_at >= ?
		ORDER BY id DESC LIMIT 1`, i.ProjectID, EnvDev, i.CreatedAt).Scan(&branch)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && branch != devBranch, err
}

// ReconcileTemplate returns the container template an unfinished reconcile
// proposes, or false: the node's firewall opens its dev ports for the
// trial deployments.
func (s *Store) ReconcileTemplate(ctx context.Context, projectID int64) (compose.Template, bool) {
	i, err := s.GetImport(ctx, projectID)
	if err != nil || !i.Locked || !i.Reconcile() || i.ProposalID == 0 {
		return compose.Template{}, false
	}
	p, err := s.GetTemplateProposal(ctx, projectID, i.ProposalID)
	if err != nil || p.SpecError != "" {
		return compose.Template{}, false
	}
	return p.Spec, true
}

// CreateReconcileRun queues a Reconcile run whose repository tools and run
// branch start from repoBase.
func (s *Store) CreateReconcileRun(ctx context.Context, workflowID int64, input, repoBase string) (int64, error) {
	return s.createRun(ctx, workflowID, 0, TriggerReconcile, input, nil, nil, repoBase)
}
