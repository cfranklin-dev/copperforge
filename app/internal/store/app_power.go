package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Turning an environment's app off and on, and its background health check
// (issue #194).

// ErrEnvOff means a deployment was refused because an administrator turned
// the environment off: only a person's redeploy (Deployment.TurnOn) or
// turning it on ends that.
var ErrEnvOff = errors.New("this environment is turned off: turn it on or redeploy it")

// Off reports whether an administrator turned the environment's app off.
func (c DeployConfig) Off(env string) bool {
	if env == EnvDev {
		return c.DevOff
	}
	return c.ProdOff
}

// Stopped reports whether the environment's app is stopped on purpose:
// turned off, or dev parked while it matches prod (issue #162). Its tunnel
// routes are left out meanwhile.
func (c DeployConfig) Stopped(env string) bool {
	return c.Off(env) || env == EnvDev && c.DevParked
}

func offColumn(env string) string {
	if env == EnvDev {
		return "dev_off"
	}
	return "prod_off"
}

// SetEnvOff marks an environment's app as turned off or on, and forgets its
// last health check. It returns ErrConflict while a deployment of the
// project is active, so a deployment and a stop never cross. Turning dev on
// also ends its parking.
func (s *Store) SetEnvOff(ctx context.Context, projectID int64, env string, off bool) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		active, err := deploymentActive(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if active {
			return ErrConflict
		}
		set := offColumn(env) + ` = ?`
		if env == EnvDev && !off {
			set += `, dev_parked = 0`
		}
		res, err := tx.ExecContext(ctx, `UPDATE project_deployments SET `+set+`, updated_at = ? WHERE project_id = ?`, off, s.now(), projectID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM app_health WHERE project_id = ? AND env = ?`, projectID, env); err != nil {
			return err
		}
		return affected(res)
	})
}

// RestoreEnvOff puts an environment's off and parked marks back to what cfg
// says, when its app could not be stopped or started after SetEnvOff. It
// does nothing once a deployment is active: that decides the app's state.
func (s *Store) RestoreEnvOff(ctx context.Context, cfg DeployConfig, env string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		active, err := deploymentActive(ctx, tx, cfg.ProjectID)
		if err != nil || active {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE project_deployments SET `+offColumn(env)+` = ?, dev_parked = ?, updated_at = ? WHERE project_id = ?`,
			cfg.Off(env), cfg.DevParked, s.now(), cfg.ProjectID)
		return err
	})
}

// deploymentActive reports whether the project has a deployment that has not
// ended, inside a transaction.
func deploymentActive(ctx context.Context, tx *sql.Tx, projectID int64) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM deployments WHERE project_id = ? AND status IN (?, ?, ?, ?)`,
		projectID, DeployQueued, DeployReviewing, DeployDeploying, DeployVerifying).Scan(&n)
	return n > 0, err
}

// admitDeployment refuses a deployment to an environment that is turned off
// (ErrEnvOff), or turns the environment on for one a person asked for.
func (s *Store) admitDeployment(ctx context.Context, tx *sql.Tx, projectID int64, env string, turnOn bool) error {
	col := offColumn(env)
	var off bool
	err := tx.QueryRowContext(ctx, `SELECT `+col+` FROM project_deployments WHERE project_id = ?`, projectID).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !off {
		return nil
	}
	if err != nil {
		return err
	}
	if !turnOn {
		return ErrEnvOff
	}
	_, err = tx.ExecContext(ctx, `UPDATE project_deployments SET `+col+` = 0 WHERE project_id = ?`, projectID)
	return err
}

// LatestDeployment returns the project's newest deployment to an
// environment, whatever its status, without its log; or ErrNotFound.
func (s *Store) LatestDeployment(ctx context.Context, projectID int64, env string) (Deployment, error) {
	return scanDeployment(s.db.R.QueryRowContext(ctx, `SELECT `+deploymentColsNoLog+` FROM deployments
		WHERE project_id = ? AND env = ? ORDER BY id DESC LIMIT 1`, projectID, env))
}

// DeployedTo reports whether a deployment to the environment on this node
// ever succeeded, so there is an app to stop, start or check.
func (s *Store) DeployedTo(ctx context.Context, projectID int64, env string, nodeID int64) (bool, error) {
	var ok bool
	err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM deployments
		WHERE project_id = ? AND env = ? AND node_id = ? AND status = ?)`, projectID, env, nodeID, DeploySucceeded).Scan(&ok)
	return ok, err
}

// App health states.
const (
	HealthUnknown = ""
	HealthUp      = "up"
	HealthDown    = "down"
)

// AppHealth is the last background health check of an environment's app.
type AppHealth struct {
	ProjectID int64
	Env       string
	State     string
	Detail    string   // why the last check failed
	Online    []string // the addresses that answered
	Failures  int      // failed checks in a row
	CheckedAt time.Time
	ChangedAt time.Time // when State last changed
}

// GetAppHealth returns an environment's last check, or ErrNotFound.
func (s *Store) GetAppHealth(ctx context.Context, projectID int64, env string) (AppHealth, error) {
	h := AppHealth{ProjectID: projectID, Env: env}
	var online string
	err := s.db.R.QueryRowContext(ctx, `SELECT state, detail, online, failures, checked_at, changed_at FROM app_health
		WHERE project_id = ? AND env = ?`, projectID, env).Scan(&h.State, &h.Detail, &online, &h.Failures, &h.CheckedAt, &h.ChangedAt)
	if err != nil {
		return h, mapErr(err)
	}
	_ = json.Unmarshal([]byte(online), &h.Online)
	return h, nil
}

// SaveAppHealth records a check, unless the app was stopped on purpose or a
// deployment started while it ran: then its result says nothing about the
// app, and it reports false.
func (s *Store) SaveAppHealth(ctx context.Context, h AppHealth) (bool, error) {
	online, err := json.Marshal(h.Online)
	if err != nil {
		return false, err
	}
	saved := false
	err = s.tx(ctx, func(tx *sql.Tx) error {
		active, err := deploymentActive(ctx, tx, h.ProjectID)
		if err != nil || active {
			return err
		}
		var off, parked bool
		err = tx.QueryRowContext(ctx, `SELECT `+offColumn(h.Env)+`, dev_parked FROM project_deployments WHERE project_id = ?`, h.ProjectID).Scan(&off, &parked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil || off || parked && h.Env == EnvDev {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO app_health (project_id, env, state, detail, online, failures, checked_at, changed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (project_id, env) DO UPDATE SET state = excluded.state, detail = excluded.detail,
			online = excluded.online, failures = excluded.failures, checked_at = excluded.checked_at, changed_at = excluded.changed_at`,
			h.ProjectID, h.Env, h.State, h.Detail, string(online), h.Failures, h.CheckedAt.UTC(), h.ChangedAt.UTC())
		saved = err == nil
		return err
	})
	return saved, err
}

// DeleteAppHealth forgets an environment's last check.
func (s *Store) DeleteAppHealth(ctx context.Context, projectID int64, env string) error {
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM app_health WHERE project_id = ? AND env = ?`, projectID, env)
	return err
}

// settingBuiltinAdminColumns holds the built-in administrator's Projects
// list columns, who has no row in users.
const settingBuiltinAdminColumns = "project_columns_builtin_admin"

// ProjectColumns returns the Projects list columns a user chose,
// comma-separated ("" = the standard set).
func (s *Store) ProjectColumns(ctx context.Context, userID int64) (string, error) {
	if userID == 0 {
		v, _, err := s.GetSetting(ctx, settingBuiltinAdminColumns)
		return v, err
	}
	var v string
	err := s.db.R.QueryRowContext(ctx, `SELECT project_columns FROM users WHERE id = ?`, userID).Scan(&v)
	return v, mapErr(err)
}

// SetProjectColumns saves a user's Projects list columns.
func (s *Store) SetProjectColumns(ctx context.Context, userID int64, columns string) error {
	if userID == 0 {
		return s.SetSetting(ctx, settingBuiltinAdminColumns, columns)
	}
	res, err := s.db.W.ExecContext(ctx, `UPDATE users SET project_columns = ? WHERE id = ?`, columns, userID)
	if err != nil {
		return err
	}
	return affected(res)
}
