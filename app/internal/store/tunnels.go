package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// Cloudflare Tunnels (issue #142): one tunnel per node and its routes.

// Setting keys of the global Cloudflare API access.
const (
	SettingCloudflareAccount = "cloudflare_account"
	SettingCloudflareToken   = "cloudflare_token" // write-only in the UI
)

// CloudflareSettings is the global Cloudflare API access.
type CloudflareSettings struct {
	AccountID string
	Token     string
}

// Enabled reports whether both the account and the token are set.
func (c CloudflareSettings) Enabled() bool { return c.AccountID != "" && c.Token != "" }

// Cloudflare loads the global Cloudflare settings.
func (s *Store) Cloudflare(ctx context.Context) (CloudflareSettings, error) {
	var c CloudflareSettings
	var err error
	if c.AccountID, _, err = s.GetSetting(ctx, SettingCloudflareAccount); err != nil {
		return c, err
	}
	c.Token, _, err = s.GetSetting(ctx, SettingCloudflareToken)
	return c, err
}

// Tunnel states.
const (
	TunnelInstalling = "installing" // being created or (re)installed on the node
	TunnelOn         = "on"
	TunnelFailed     = "failed"   // the last install failed (Error says why)
	TunnelRemoving   = "removing" // being turned off
)

// NodeTunnel is a node's Cloudflare tunnel.
type NodeTunnel struct {
	NodeID    int64
	TunnelID  string
	Name      string
	State     string
	Version   string
	Error     string
	UpdatedAt time.Time
}

const tunnelCols = `node_id, tunnel_id, name, state, version, error, updated_at`

func scanTunnel(row interface{ Scan(...any) error }) (NodeTunnel, error) {
	var t NodeTunnel
	err := row.Scan(&t.NodeID, &t.TunnelID, &t.Name, &t.State, &t.Version, &t.Error, &t.UpdatedAt)
	return t, err
}

// GetTunnel returns a node's tunnel; ErrNotFound when it has none.
func (s *Store) GetTunnel(ctx context.Context, nodeID int64) (NodeTunnel, error) {
	t, err := scanTunnel(s.db.R.QueryRowContext(ctx, `SELECT `+tunnelCols+` FROM node_tunnels WHERE node_id = ?`, nodeID))
	return t, mapErr(err)
}

// ListTunnels returns every node's tunnel.
func (s *Store) ListTunnels(ctx context.Context) ([]NodeTunnel, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+tunnelCols+` FROM node_tunnels ORDER BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeTunnel
	for rows.Next() {
		t, err := scanTunnel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// StartTunnel marks a node's tunnel as being installed, creating its row
// (with the given name) when there is none. It returns ErrConflict while
// the tunnel is already being installed or removed.
func (s *Store) StartTunnel(ctx context.Context, nodeID int64, name string) (NodeTunnel, error) {
	var t NodeTunnel
	err := s.tx(ctx, func(tx *sql.Tx) error {
		cur, err := scanTunnel(tx.QueryRowContext(ctx, `SELECT `+tunnelCols+` FROM node_tunnels WHERE node_id = ?`, nodeID))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `INSERT INTO node_tunnels (node_id, name, state, updated_at) VALUES (?, ?, ?, ?)`,
				nodeID, name, TunnelInstalling, s.now()); err != nil {
				return mapErr(err)
			}
		case err != nil:
			return err
		case cur.State == TunnelInstalling || cur.State == TunnelRemoving:
			return ErrConflict
		default:
			if _, err := tx.ExecContext(ctx, `UPDATE node_tunnels SET state = ?, error = '', updated_at = ? WHERE node_id = ?`,
				TunnelInstalling, s.now(), nodeID); err != nil {
				return err
			}
		}
		t, err = scanTunnel(tx.QueryRowContext(ctx, `SELECT `+tunnelCols+` FROM node_tunnels WHERE node_id = ?`, nodeID))
		return err
	})
	return t, err
}

// SetTunnelID records the tunnel Cloudflare created.
func (s *Store) SetTunnelID(ctx context.Context, nodeID int64, tunnelID string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE node_tunnels SET tunnel_id = ?, updated_at = ? WHERE node_id = ?`, tunnelID, s.now(), nodeID)
	return err
}

// FinishTunnel ends an install: on with the installed version, or failed
// with the reason.
func (s *Store) FinishTunnel(ctx context.Context, nodeID int64, version, errMsg string) error {
	state := TunnelOn
	if errMsg != "" {
		state = TunnelFailed
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE node_tunnels SET state = ?, version = CASE WHEN ? = '' THEN version ELSE ? END,
		error = ?, updated_at = ? WHERE node_id = ?`, state, version, version, errMsg, s.now(), nodeID)
	return err
}

// RemovingTunnel marks a tunnel as being turned off; ErrConflict while it
// is being installed or already removed.
func (s *Store) RemovingTunnel(ctx context.Context, nodeID int64) (NodeTunnel, error) {
	var t NodeTunnel
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var err error
		t, err = scanTunnel(tx.QueryRowContext(ctx, `SELECT `+tunnelCols+` FROM node_tunnels WHERE node_id = ?`, nodeID))
		if err != nil {
			return mapErr(err)
		}
		if t.State == TunnelInstalling || t.State == TunnelRemoving {
			return ErrConflict
		}
		t.State = TunnelRemoving
		_, err = tx.ExecContext(ctx, `UPDATE node_tunnels SET state = ?, updated_at = ? WHERE node_id = ?`, TunnelRemoving, s.now(), nodeID)
		return err
	})
	return t, err
}

// FailTunnel puts a tunnel that could not be removed back as failed.
func (s *Store) FailTunnel(ctx context.Context, nodeID int64, errMsg string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE node_tunnels SET state = ?, error = ?, updated_at = ? WHERE node_id = ?`,
		TunnelFailed, errMsg, s.now(), nodeID)
	return err
}

// DeleteTunnel removes a node's tunnel and its routes.
func (s *Store) DeleteTunnel(ctx context.Context, nodeID int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM tunnel_routes WHERE node_id = ?`, nodeID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM node_tunnels WHERE node_id = ?`, nodeID)
		return err
	})
}

// FailInterruptedTunnels marks installs and removals a restart cut short
// as failed, so they can be started again.
func (s *Store) FailInterruptedTunnels(ctx context.Context) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE node_tunnels SET state = ?, error = 'Copperforge restarted while this ran; start it again', updated_at = ?
		WHERE state IN (?, ?)`, TunnelFailed, s.now(), TunnelInstalling, TunnelRemoving)
	return err
}

// DNS states of a route.
const (
	DNSPending = "pending"
	DNSOK      = "ok"
	DNSError   = "error"
)

// TunnelRoute publishes an app or a localhost port at a hostname.
type TunnelRoute struct {
	ID          int64
	NodeID      int64
	Hostname    string
	ZoneID      string
	ZoneName    string
	ProjectID   int64 // 0 = a localhost port
	ProjectName string
	Env         string
	Scheme      string
	Port        int
	NoVerify    bool
	TunnelOnly  bool
	PrevHealth  string // the environment's health URL before tunnel only moved it to Hostname
	DNSRecordID string
	DNSState    string
	DNSError    string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// App reports whether the route publishes a deployed project app.
func (r TunnelRoute) App() bool { return r.ProjectID != 0 }

const routeCols = `r.id, r.node_id, r.hostname, r.zone_id, r.zone_name, COALESCE(r.project_id, 0), COALESCE(p.name, ''), r.env, r.scheme, r.port,
	r.no_verify, r.tunnel_only, r.prev_health, r.dns_record_id, r.dns_state, r.dns_error, r.created_at, r.updated_at`

const routeFrom = ` FROM tunnel_routes r LEFT JOIN projects p ON p.id = r.project_id`

func scanRoute(row interface{ Scan(...any) error }) (TunnelRoute, error) {
	var r TunnelRoute
	err := row.Scan(&r.ID, &r.NodeID, &r.Hostname, &r.ZoneID, &r.ZoneName, &r.ProjectID, &r.ProjectName, &r.Env, &r.Scheme, &r.Port,
		&r.NoVerify, &r.TunnelOnly, &r.PrevHealth, &r.DNSRecordID, &r.DNSState, &r.DNSError, &r.CreatedAt, &r.UpdatedAt)
	return r, err
}

func (s *Store) listRoutes(ctx context.Context, where string, args ...any) ([]TunnelRoute, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+routeCols+routeFrom+` WHERE `+where+` ORDER BY r.hostname`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TunnelRoute
	for rows.Next() {
		r, err := scanRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// NodeRoutes lists a node's routes by hostname.
func (s *Store) NodeRoutes(ctx context.Context, nodeID int64) ([]TunnelRoute, error) {
	return s.listRoutes(ctx, `r.node_id = ?`, nodeID)
}

// ProjectRoutes lists the routes to a project's apps.
func (s *Store) ProjectRoutes(ctx context.Context, projectID int64) ([]TunnelRoute, error) {
	return s.listRoutes(ctx, `r.project_id = ?`, projectID)
}

// GetRoute returns a route; ErrNotFound when it does not exist.
func (s *Store) GetRoute(ctx context.Context, id int64) (TunnelRoute, error) {
	r, err := scanRoute(s.db.R.QueryRowContext(ctx, `SELECT `+routeCols+routeFrom+` WHERE r.id = ?`, id))
	return r, mapErr(err)
}

// SaveRoute inserts a route (ID 0) or updates one; a hostname already in
// use is ErrConflict. The DNS fields are saved too.
func (s *Store) SaveRoute(ctx context.Context, r TunnelRoute) (TunnelRoute, error) {
	var pid any
	if r.ProjectID != 0 {
		pid = r.ProjectID
	}
	now := s.now()
	if r.ID == 0 {
		res, err := s.db.W.ExecContext(ctx, `INSERT INTO tunnel_routes (node_id, hostname, zone_id, zone_name, project_id, env, scheme, port,
			no_verify, tunnel_only, prev_health, dns_record_id, dns_state, dns_error, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.NodeID, r.Hostname, r.ZoneID, r.ZoneName, pid, r.Env, r.Scheme, r.Port, r.NoVerify, r.TunnelOnly, r.PrevHealth, r.DNSRecordID, r.DNSState, r.DNSError, now, now)
		if err != nil {
			return r, mapErr(err)
		}
		r.ID, _ = res.LastInsertId()
	} else {
		res, err := s.db.W.ExecContext(ctx, `UPDATE tunnel_routes SET node_id = ?, hostname = ?, zone_id = ?, zone_name = ?, project_id = ?, env = ?,
			scheme = ?, port = ?, no_verify = ?, tunnel_only = ?, prev_health = ?, dns_record_id = ?, dns_state = ?, dns_error = ?, updated_at = ? WHERE id = ?`,
			r.NodeID, r.Hostname, r.ZoneID, r.ZoneName, pid, r.Env, r.Scheme, r.Port, r.NoVerify, r.TunnelOnly, r.PrevHealth, r.DNSRecordID, r.DNSState, r.DNSError, now, r.ID)
		if err != nil {
			return r, mapErr(err)
		}
		if err := affected(res); err != nil {
			return r, err
		}
	}
	return s.GetRoute(ctx, r.ID)
}

// SetRouteDNS records the state of a route's DNS record.
func (s *Store) SetRouteDNS(ctx context.Context, id int64, recordID, state, errMsg string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE tunnel_routes SET dns_record_id = ?, dns_state = ?, dns_error = ?, updated_at = ? WHERE id = ?`,
		recordID, state, errMsg, s.now(), id)
	return err
}

// RouteHostnameTaken reports whether a route other than except uses host.
func (s *Store) RouteHostnameTaken(ctx context.Context, host string, except int64) (bool, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM tunnel_routes WHERE hostname = ? AND id != ?`, host, except).Scan(&n)
	return n > 0, err
}

// DeleteRoute removes a route.
func (s *Store) DeleteRoute(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM tunnel_routes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return affected(res)
}

// TunnelOnlyApps returns the apps on a node whose public port is closed
// because a route of the node's working tunnel publishes them: keys are
// "<project ID>/<env>". A tunnel being (re)installed counts as working
// (a reinstall must not reopen ports; a first install has no routes yet);
// one that is off, failed or being removed closes nothing.
func (s *Store) TunnelOnlyApps(ctx context.Context, nodeID int64) (map[string]bool, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT r.project_id, r.env FROM tunnel_routes r JOIN node_tunnels t ON t.node_id = r.node_id
		WHERE r.node_id = ? AND r.tunnel_only = 1 AND r.project_id IS NOT NULL AND t.state IN (?, ?)`, nodeID, TunnelOn, TunnelInstalling)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var pid int64
		var env string
		if err := rows.Scan(&pid, &env); err != nil {
			return nil, err
		}
		out[AppKey(pid, env)] = true
	}
	return out, rows.Err()
}

// AppKey names a project's app in an environment.
func AppKey(projectID int64, env string) string { return strconv.FormatInt(projectID, 10) + "/" + env }

// SetHealthURL changes an environment's health check URL alone.
func (s *Store) SetHealthURL(ctx context.Context, projectID int64, env, url string) error {
	col := "health_url"
	if env == EnvDev {
		col = "dev_health_url"
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE project_deployments SET `+col+` = ?, updated_at = ? WHERE project_id = ?`, url, s.now(), projectID)
	return err
}
