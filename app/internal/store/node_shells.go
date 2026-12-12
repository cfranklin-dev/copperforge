package store

import (
	"context"
	"database/sql"
	"time"
)

// Node shell sessions (issue #126 phase 3, migration 0048).

// Limits on recorded shells.
const (
	MaxShellTranscript = 1 << 20 // bytes kept per session (the tail)
	MaxShellsPerNode   = 50      // sessions kept per node
)

// NodeShell is a recorded terminal session.
type NodeShell struct {
	ID         int64
	NodeID     int64
	Actor      string
	OpenedAt   time.Time
	ClosedAt   *time.Time
	Reason     string
	Transcript []byte // empty in lists
	Truncated  bool
	Bytes      int64
}

// Duration is how long the session lasted (so far).
func (s NodeShell) Duration() time.Duration {
	end := time.Now()
	if s.ClosedAt != nil {
		end = *s.ClosedAt
	}
	return end.Sub(s.OpenedAt).Round(time.Second)
}

// OpenNodeShell records a new session and prunes the node's oldest beyond
// MaxShellsPerNode.
func (s *Store) OpenNodeShell(ctx context.Context, nodeID int64, actor string) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO node_shells (node_id, actor, opened_at) VALUES (?, ?, ?)`, nodeID, actor, s.now())
		if err != nil {
			return mapErr(err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM node_shells WHERE node_id = ? AND id NOT IN
			(SELECT id FROM node_shells WHERE node_id = ? ORDER BY id DESC LIMIT ?)`, nodeID, nodeID, MaxShellsPerNode)
		return err
	})
	return id, err
}

// CloseNodeShell stores a session's end and transcript (its tail when
// longer than MaxShellTranscript).
func (s *Store) CloseNodeShell(ctx context.Context, id int64, reason string, transcript []byte, total int64) error {
	if transcript == nil {
		transcript = []byte{} // a nil slice would be stored as NULL
	}
	truncated := total > int64(len(transcript))
	if len(transcript) > MaxShellTranscript {
		transcript, truncated = transcript[len(transcript)-MaxShellTranscript:], true
	}
	_, err := s.db.W.ExecContext(ctx, `UPDATE node_shells SET closed_at = ?, reason = ?, transcript = ?, truncated = ?, bytes = ?
		WHERE id = ? AND closed_at IS NULL`, s.now(), reason, transcript, truncated, total, id)
	return err
}

// CloseOpenNodeShells ends sessions a restart cut off.
func (s *Store) CloseOpenNodeShells(ctx context.Context, reason string) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `UPDATE node_shells SET closed_at = ?, reason = ? WHERE closed_at IS NULL`, s.now(), reason)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ListNodeShells returns a node's sessions, newest first, without
// transcripts.
func (s *Store) ListNodeShells(ctx context.Context, nodeID int64) ([]NodeShell, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, node_id, actor, opened_at, closed_at, reason, truncated, bytes
		FROM node_shells WHERE node_id = ? ORDER BY id DESC`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeShell
	for rows.Next() {
		var n NodeShell
		var closed sql.NullTime
		if err := rows.Scan(&n.ID, &n.NodeID, &n.Actor, &n.OpenedAt, &closed, &n.Reason, &n.Truncated, &n.Bytes); err != nil {
			return nil, err
		}
		n.ClosedAt = nullTime(closed)
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNodeShell returns one session of a node with its transcript.
func (s *Store) GetNodeShell(ctx context.Context, nodeID, id int64) (NodeShell, error) {
	var n NodeShell
	var closed sql.NullTime
	err := s.db.R.QueryRowContext(ctx, `SELECT id, node_id, actor, opened_at, closed_at, reason, transcript, truncated, bytes
		FROM node_shells WHERE node_id = ? AND id = ?`, nodeID, id).
		Scan(&n.ID, &n.NodeID, &n.Actor, &n.OpenedAt, &closed, &n.Reason, &n.Transcript, &n.Truncated, &n.Bytes)
	n.ClosedAt = nullTime(closed)
	return n, mapErr(err)
}

// UserPasswordHash returns a user's bcrypt hash (shell re-authentication).
func (s *Store) UserPasswordHash(ctx context.Context, id int64) (string, error) {
	var h string
	err := s.db.R.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, id).Scan(&h)
	return h, mapErr(err)
}

// DeleteNodeShell removes a recorded session of a node.
func (s *Store) DeleteNodeShell(ctx context.Context, nodeID, id int64) error {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM node_shells WHERE node_id = ? AND id = ?`, nodeID, id)
	if err != nil {
		return err
	}
	return affected(res)
}
