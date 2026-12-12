package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Nodes (issue #126): remote servers that run the coppersmith agent. See
// migration 0046 for the enrollment flow.

// Node statuses.
const (
	NodeInvited = "invited" // added; waiting for the agent to enroll with the join token
	NodePending = "pending" // enrolled; waiting for an administrator's approval
	NodeActive  = "active"  // approved; the agent may connect
)

// Node roles.
const (
	NodeDev  = "dev"
	NodeProd = "prod"
)

// JoinTokenTTL is how long a node's join token stays valid.
const JoinTokenTTL = time.Hour

// SettingNodeURL is the URL nodes use to reach Copperforge ("" = derived
// from the administrator's request).
const SettingNodeURL = "node_url"

// Node errors.
var (
	// ErrJoinToken means a join token is unknown, used or expired.
	ErrJoinToken = errors.New("the join token is invalid, used or expired")
	// ErrNodeActive means an approved node cannot be re-enrolled; delete it
	// and add it again instead.
	ErrNodeActive = errors.New("the node is approved")
	// ErrNodeKeyChanged means the node's key is not the one being
	// approved (it was rejected and enrolled again meanwhile).
	ErrNodeKeyChanged = errors.New("the node's key changed")
)

// Node is a remote server. Facts holds the agent's latest
// self-description as JSON (untrusted display data).
type Node struct {
	ID            int64
	Name          string
	Role          string
	Docker        bool
	Status        string
	JoinExpiresAt *time.Time
	PublicKey     string
	Hostname      string
	EnrollIP      string
	OSID          string
	OSVersion     string
	Arch          string
	AgentVersion  string
	Facts         string
	LastSeenAt    *time.Time
	ApprovedAt    *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time

	// Settings and setup (phase 2, migration 0047).
	Firewall        bool
	ExtraPorts      string // comma-separated TCP ports
	AutoUpgrades    bool
	SetupWanted     bool
	SetupStatus     string // "" | NodeSetupRunning | NodeSetupSucceeded | NodeSetupFailed
	SetupSteps      string // JSON: step -> {state, detail}
	SetupLog        string
	SetupError      string
	SetupStartedAt  *time.Time
	SetupFinishedAt *time.Time

	LogSources string // monitored logs, one per line (phase 4)
}

// Setup statuses.
const (
	NodeSetupRunning   = "running"
	NodeSetupSucceeded = "succeeded"
	NodeSetupFailed    = "failed"
)

// MaxNodeSetupLog caps the stored setup log (the tail is kept).
const MaxNodeSetupLog = 256 << 10

// NodeSettings are what an administrator edits on a node's Settings tab.
type NodeSettings struct {
	Name         string
	Role         string
	Docker       bool
	Firewall     bool
	ExtraPorts   string
	AutoUpgrades bool
}

// JoinValid reports whether the node's join token can still be used.
func (n Node) JoinValid(now time.Time) bool {
	return n.Status == NodeInvited && n.JoinExpiresAt != nil && now.Before(*n.JoinExpiresAt)
}

const nodeCols = `id, name, role, docker, status, join_expires_at, public_key, hostname, enroll_ip, os_id, os_version,
	arch, agent_version, facts, last_seen_at, approved_at, created_at, updated_at,
	firewall, extra_ports, auto_upgrades, setup_wanted, setup_status, setup_steps, setup_log, setup_error,
	setup_started_at, setup_finished_at, log_sources`

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var exp, seen, appr, sst, sfin sql.NullTime
	err := row.Scan(&n.ID, &n.Name, &n.Role, &n.Docker, &n.Status, &exp, &n.PublicKey, &n.Hostname, &n.EnrollIP,
		&n.OSID, &n.OSVersion, &n.Arch, &n.AgentVersion, &n.Facts, &seen, &appr, &n.CreatedAt, &n.UpdatedAt,
		&n.Firewall, &n.ExtraPorts, &n.AutoUpgrades, &n.SetupWanted, &n.SetupStatus, &n.SetupSteps, &n.SetupLog, &n.SetupError,
		&sst, &sfin, &n.LogSources)
	n.JoinExpiresAt, n.LastSeenAt, n.ApprovedAt = nullTime(exp), nullTime(seen), nullTime(appr)
	n.SetupStartedAt, n.SetupFinishedAt = nullTime(sst), nullTime(sfin)
	return n, err
}

func hashJoinToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

// ListNodes returns every node by name.
func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY name COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNode returns a node by ID.
func (s *Store) GetNode(ctx context.Context, id int64) (Node, error) {
	n, err := scanNode(s.db.R.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id))
	return n, mapErr(err)
}

// CreateNode adds an invited node with its settings and a join token (the
// caller generates it; only its hash is stored). A duplicate name is
// ErrConflict.
func (s *Store) CreateNode(ctx context.Context, ns NodeSettings, token string) (Node, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO nodes (name, role, docker, firewall, extra_ports, auto_upgrades, status,
		join_token_hash, join_expires_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ns.Name, ns.Role, ns.Docker, ns.Firewall, ns.ExtraPorts, ns.AutoUpgrades, NodeInvited, hashJoinToken(token), now.Add(JoinTokenTTL), now, now)
	if err != nil {
		return Node{}, mapErr(err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Node{}, err
	}
	return s.GetNode(ctx, id)
}

// ResetNodeJoin gives a node a new join token and puts it back to invited,
// forgetting its key: the server must enroll again. Used when a token
// expired or a pending enrollment was not the expected server. An approved
// node is ErrNodeActive.
func (s *Store) ResetNodeJoin(ctx context.Context, id int64, token string) error {
	now := s.now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM nodes WHERE id = ?`, id).Scan(&status); err != nil {
			return mapErr(err)
		}
		if status == NodeActive {
			return ErrNodeActive
		}
		_, err := tx.ExecContext(ctx, `UPDATE nodes SET status = ?, join_token_hash = ?, join_expires_at = ?, public_key = '',
			hostname = '', enroll_ip = '', os_id = '', os_version = '', arch = '', approved_at = NULL, updated_at = ? WHERE id = ?`,
			NodeInvited, hashJoinToken(token), now.Add(JoinTokenTTL), now, id)
		return mapErr(err)
	})
}

// NodeByJoinToken returns the invited node a valid join token belongs to.
func (s *Store) NodeByJoinToken(ctx context.Context, token string) (Node, error) {
	if token == "" {
		return Node{}, ErrJoinToken
	}
	n, err := scanNode(s.db.R.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE join_token_hash = ?`, hashJoinToken(token)))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !n.JoinValid(s.now())) {
		return Node{}, ErrJoinToken
	}
	return n, err
}

// Enrollment is what an agent sends when it enrolls.
type Enrollment struct {
	Token     string
	PublicKey string
	Hostname  string
	IP        string
	OSID      string
	OSVersion string
	Arch      string
}

// EnrollNode consumes a join token: the node records the agent's key and
// becomes pending. The token cannot be used again. ErrJoinToken when the
// token is not valid; ErrConflict when the key belongs to another node.
func (s *Store) EnrollNode(ctx context.Context, e Enrollment) (Node, error) {
	now := s.now()
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id FROM nodes WHERE join_token_hash = ? AND status = ? AND join_expires_at > ?`,
			hashJoinToken(e.Token), NodeInvited, now).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrJoinToken
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE nodes SET status = ?, join_token_hash = '', join_expires_at = NULL, public_key = ?,
			hostname = ?, enroll_ip = ?, os_id = ?, os_version = ?, arch = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`,
			NodePending, e.PublicKey, e.Hostname, e.IP, e.OSID, e.OSVersion, e.Arch, now, now, id)
		return mapErr(err)
	})
	if err != nil {
		return Node{}, err
	}
	return s.GetNode(ctx, id)
}

// ApproveNode activates a pending node whose key is publicKey, the key
// the administrator checked. A node that is not pending is ErrNotFound; a
// different key (rejected and enrolled again meanwhile) is
// ErrNodeKeyChanged.
func (s *Store) ApproveNode(ctx context.Context, id int64, publicKey string) error {
	now := s.now()
	return s.tx(ctx, func(tx *sql.Tx) error {
		var status, key string
		if err := tx.QueryRowContext(ctx, `SELECT status, public_key FROM nodes WHERE id = ?`, id).Scan(&status, &key); err != nil {
			return mapErr(err)
		}
		if status != NodePending {
			return ErrNotFound
		}
		if publicKey == "" || key != publicKey {
			return ErrNodeKeyChanged
		}
		_, err := tx.ExecContext(ctx, `UPDATE nodes SET status = ?, approved_at = ?, setup_wanted = 1, updated_at = ? WHERE id = ?`,
			NodeActive, now, now, id)
		return err
	})
}

// DeleteNode removes a node; its agent is refused from then on.
func (s *Store) DeleteNode(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return affected(res)
}

// NodeSeen records an agent connection or heartbeat: when, its version,
// and (when non-nil) its facts.
func (s *Store) NodeSeen(ctx context.Context, id int64, version string, facts any) error {
	now := s.now()
	if facts == nil {
		_, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET last_seen_at = ?, agent_version = ? WHERE id = ?`, now, version, id)
		return err
	}
	b, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	_, err = s.db.W.ExecContext(ctx, `UPDATE nodes SET last_seen_at = ?, agent_version = ?, facts = ? WHERE id = ?`, now, version, string(b), id)
	return err
}

// UpdateNodeSettings saves a node's settings and marks it for setup. A
// duplicate name is ErrConflict.
func (s *Store) UpdateNodeSettings(ctx context.Context, id int64, ns NodeSettings) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET name = ?, role = ?, docker = ?, firewall = ?, extra_ports = ?,
		auto_upgrades = ?, setup_wanted = 1, updated_at = ? WHERE id = ?`,
		ns.Name, ns.Role, ns.Docker, ns.Firewall, ns.ExtraPorts, ns.AutoUpgrades, s.now(), id)
	if err != nil {
		return mapErr(err)
	}
	return affected(res)
}

// RequestNodeSetup marks an approved node for setup (Re-run setup).
func (s *Store) RequestNodeSetup(ctx context.Context, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET setup_wanted = 1 WHERE id = ? AND status = ?`, id, NodeActive)
	if err != nil {
		return err
	}
	return affected(res)
}

// ClaimNodeSetup starts a wanted setup: the node must be approved, want a
// setup and have none running. It clears the previous log and returns the
// node with the settings to apply; ok is false when there is nothing to do.
func (s *Store) ClaimNodeSetup(ctx context.Context, id int64) (Node, bool, error) {
	now := s.now()
	res, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET setup_wanted = 0, setup_status = ?, setup_steps = '{}', setup_log = '',
		setup_error = '', setup_started_at = ?, setup_finished_at = NULL
		WHERE id = ? AND status = ? AND setup_wanted = 1 AND setup_status <> ?`, NodeSetupRunning, now, id, NodeActive, NodeSetupRunning)
	if err != nil {
		return Node{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return Node{}, false, nil
	}
	node, err := s.GetNode(ctx, id)
	return node, err == nil, err
}

// SetNodeSetupProgress saves a running setup's step states and log.
func (s *Store) SetNodeSetupProgress(ctx context.Context, id int64, steps, log string) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET setup_steps = ?, setup_log = ? WHERE id = ? AND setup_status = ?`,
		steps, tailString(log, MaxNodeSetupLog), id, NodeSetupRunning)
	return err
}

// FinishNodeSetup ends a running setup. retry marks it wanted again (the
// agent disconnected mid-setup), so it starts over on the next connect.
func (s *Store) FinishNodeSetup(ctx context.Context, id int64, status, steps, log, errMsg string, retry bool) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET setup_status = ?, setup_steps = ?, setup_log = ?, setup_error = ?,
		setup_finished_at = ?, setup_wanted = CASE WHEN ? THEN 1 ELSE setup_wanted END WHERE id = ? AND setup_status = ?`,
		status, steps, tailString(log, MaxNodeSetupLog), errMsg, s.now(), retry, id, NodeSetupRunning)
	return err
}

// FailRunningNodeSetups ends setups a restart interrupted; they run again
// when their agents reconnect.
func (s *Store) FailRunningNodeSetups(ctx context.Context, msg string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET setup_status = ?, setup_error = ?, setup_finished_at = ?, setup_wanted = 1
		WHERE setup_status = ?`, NodeSetupFailed, msg, s.now(), NodeSetupRunning)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// tailString keeps the last max bytes of s, on a UTF-8 boundary.
func tailString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[len(s)-max:]
	for i := 0; i < len(s) && i < 4; i++ {
		if s[i]&0xC0 != 0x80 {
			return s[i:]
		}
	}
	return s
}

// SetNodeLogSources saves a node's monitored logs (validated by the caller
// with nodeproto.ParseLogSources).
func (s *Store) SetNodeLogSources(ctx context.Context, id int64, sources string) error {
	res, err := s.db.W.ExecContext(ctx, `UPDATE nodes SET log_sources = ?, updated_at = ? WHERE id = ?`, sources, s.now(), id)
	if err != nil {
		return err
	}
	return affected(res)
}
