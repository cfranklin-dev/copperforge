package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Rigorous import (issue #170): a project created by the import wizard has
// a project_imports row. While it is locked, only the project's Import runs
// (TriggerImport) start (ClaimNextRun), promotion to prod is refused and
// every tab shows a banner; Confirm imported unlocks it.

// TriggerImport is the trigger of an Import workflow run.
const TriggerImport = "import"

// Import phases.
const (
	ImportConnect   = "connect"   // the repository could not be read yet
	ImportAnalyzing = "analyzing" // Claude is analyzing it
	ImportQuestions = "questions" // the analysis asks the administrator something, or failed
	ImportReady     = "ready"     // the analysis settled: confirm the settings
	ImportRework    = "rework"    // an Import run is reworking and verifying
	ImportReview    = "review"    // the run ended: approve and merge, or continue
	ImportMerged    = "merged"    // merged into dev: the administrator checks the dev URL
	ImportDone      = "done"      // confirmed imported (unlocked)
)

// Verification results.
const (
	TestsPassed  = "passed"
	TestsFailed  = "failed"
	TestsSkipped = "skipped"
)

// ProjectImport is a project's import state.
type ProjectImport struct {
	ProjectID     int64
	Locked        bool
	Phase         string
	Plan          string
	Answers       string
	Rounds        int
	AnalysisError string
	TestCommand   string
	IgnoreTests   bool   // a verification passes on its deployment even when the tests fail (issue #186)
	Settings      string // the confirm form's last values, URL-encoded (issue #186)
	RunID         int64
	MergeCommit   string
	CreatedAt     time.Time
	UpdatedAt     time.Time

	// Kind is KindImport or KindReconcile; the fields below are a
	// reconcile's (store/reconcile.go).
	Kind          string
	Scope         string // ScopeMinimal or ScopeFull
	Notes         string // what the administrator asked for
	HealthURL     string // checked by the trial deployments ("" = none)
	ProposalID    int64  // the proposed container template (0 = unchanged)
	BaseCommit    string // the dev commit the first run started from
	DevTip        string // where the dev branch must still be to accept
	CodeState     string // PartOpen, PartNone, PartAccepted or PartRejected
	TemplateState string
}

const importCols = `project_id, locked, phase, plan, answers, rounds, analysis_error, test_command, run_id, merge_commit, created_at, updated_at,
	kind, scope, notes, health_url, proposal_id, base_commit, dev_tip, code_state, template_state, ignore_tests, settings`

func scanImport(row interface{ Scan(...any) error }) (ProjectImport, error) {
	var i ProjectImport
	err := row.Scan(&i.ProjectID, &i.Locked, &i.Phase, &i.Plan, &i.Answers, &i.Rounds, &i.AnalysisError, &i.TestCommand,
		&i.RunID, &i.MergeCommit, &i.CreatedAt, &i.UpdatedAt,
		&i.Kind, &i.Scope, &i.Notes, &i.HealthURL, &i.ProposalID, &i.BaseCommit, &i.DevTip, &i.CodeState, &i.TemplateState, &i.IgnoreTests, &i.Settings)
	if errors.Is(err, sql.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// CreateImport starts a project's import, locked, in phase connect.
func (s *Store) CreateImport(ctx context.Context, projectID int64) error {
	now := s.now()
	_, err := s.db.W.ExecContext(ctx, `INSERT INTO project_imports (project_id, created_at, updated_at) VALUES (?, ?, ?)`, projectID, now, now)
	return err
}

// GetImport returns a project's import state (ErrNotFound when it was not
// imported with the wizard).
func (s *Store) GetImport(ctx context.Context, projectID int64) (ProjectImport, error) {
	return scanImport(s.db.R.QueryRowContext(ctx, `SELECT `+importCols+` FROM project_imports WHERE project_id = ?`, projectID))
}

// SaveImport writes the import state's editable fields.
func (s *Store) SaveImport(ctx context.Context, i ProjectImport) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE project_imports SET locked = ?, phase = ?, plan = ?, answers = ?, rounds = ?, analysis_error = ?,
		test_command = ?, run_id = ?, merge_commit = ?, updated_at = ?, health_url = ?, proposal_id = ?, base_commit = ?, dev_tip = ?,
		code_state = ?, template_state = ?, ignore_tests = ?, settings = ? WHERE project_id = ?`,
		i.Locked, i.Phase, i.Plan, i.Answers, i.Rounds, i.AnalysisError, i.TestCommand, i.RunID, i.MergeCommit, s.now(), i.HealthURL, i.ProposalID, i.BaseCommit, i.DevTip,
		i.CodeState, i.TemplateState, i.IgnoreTests, i.Settings, i.ProjectID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetImportPhase moves an import to phase, but only from one of the from
// phases (none = any); it reports whether it moved.
func (s *Store) SetImportPhase(ctx context.Context, projectID int64, phase string, from ...string) (bool, error) {
	q := `UPDATE project_imports SET phase = ?, updated_at = ? WHERE project_id = ?`
	args := []any{phase, s.now(), projectID}
	if len(from) > 0 {
		q += ` AND phase IN (?` + repeatMarks(len(from)-1) + `)`
		for _, f := range from {
			args = append(args, f)
		}
	}
	res, err := s.db.W.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClaimImportRework moves an import from one of the from phases to
// ImportRework with no run yet, so a double submit starts one run and the
// page does not judge the previous run meanwhile; it reports whether it
// moved. The caller then saves the new run's ID.
func (s *Store) ClaimImportRework(ctx context.Context, projectID int64, from ...string) (bool, error) {
	q := `UPDATE project_imports SET phase = ?, run_id = 0, updated_at = ? WHERE project_id = ? AND phase IN (?` + repeatMarks(len(from)-1) + `)`
	args := []any{ImportRework, s.now(), projectID}
	for _, f := range from {
		args = append(args, f)
	}
	res, err := s.db.W.ExecContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func repeatMarks(n int) string {
	out := ""
	for range n {
		out += ", ?"
	}
	return out
}

// ImportLocked reports whether the project is locked by an unfinished
// import or reconcile.
func (s *Store) ImportLocked(ctx context.Context, projectID int64) bool {
	var n int
	_ = s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_imports WHERE project_id = ? AND locked = 1`, projectID).Scan(&n)
	return n > 0
}

// ImportVerification is one import_verify call.
type ImportVerification struct {
	ID           int64
	ProjectID    int64
	RunID        int64
	Commit       string
	Tests        string // TestsPassed, TestsFailed or TestsSkipped
	TestsOutput  string
	DeploymentID int64
	ProposalID   int64  // the template proposal it deployed with (0 = the project's own)
	Deploy       string // the deployment's final status, or DeployFailed
	Passed       bool
	Detail       string
	CreatedAt    time.Time
}

// Short is the verified commit's short ID.
func (v ImportVerification) Short() string {
	if len(v.Commit) > 12 {
		return v.Commit[:12]
	}
	return v.Commit
}

// AddImportVerification records a verification.
func (s *Store) AddImportVerification(ctx context.Context, v ImportVerification) (int64, error) {
	var id int64
	err := s.db.W.QueryRowContext(ctx, `INSERT INTO import_verifications (project_id, run_id, commit_sha, tests, tests_output, deployment_id, deploy, passed, detail, created_at, proposal_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		v.ProjectID, v.RunID, v.Commit, v.Tests, v.TestsOutput, v.DeploymentID, v.Deploy, v.Passed, v.Detail, s.now(), v.ProposalID).Scan(&id)
	return id, err
}

// ImportVerifications returns a project's verifications, newest first.
func (s *Store) ImportVerifications(ctx context.Context, projectID int64, limit int) ([]ImportVerification, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, project_id, run_id, commit_sha, tests, tests_output, deployment_id, deploy, passed, detail, created_at, proposal_id
		FROM import_verifications WHERE project_id = ? ORDER BY id DESC LIMIT ?`, projectID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImportVerification
	for rows.Next() {
		var v ImportVerification
		if err := rows.Scan(&v.ID, &v.ProjectID, &v.RunID, &v.Commit, &v.Tests, &v.TestsOutput, &v.DeploymentID, &v.Deploy, &v.Passed, &v.Detail, &v.CreatedAt, &v.ProposalID); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RunVerifications counts a run's verifications.
func (s *Store) RunVerifications(ctx context.Context, runID int64) (int, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM import_verifications WHERE run_id = ?`, runID).Scan(&n)
	return n, err
}

// CreateImportRun queues an Import run (trigger TriggerImport). With
// repoBase set (Continue after a failed run), its repository tools and run
// branch start from that commit, the previous run branch's tip.
func (s *Store) CreateImportRun(ctx context.Context, workflowID int64, input, repoBase string) (int64, error) {
	return s.createRun(ctx, workflowID, 0, TriggerImport, input, nil, nil, repoBase)
}
