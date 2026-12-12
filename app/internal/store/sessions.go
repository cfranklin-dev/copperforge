package store

import (
	"context"
	"database/sql"
	"time"
)

// Session is a server-side login session. Only the SHA-256 hash of the
// cookie token is stored, so a database leak does not expose live sessions.
type Session struct {
	IDHash    string
	CSRFToken string
	UserID    int64 // 0 = the env-configured administrator; otherwise a user (issue #30), which may be an administrator (issue #86)
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreateSession inserts a new session.
func (s *Store) CreateSession(ctx context.Context, sess Session) error {
	_, err := s.db.W.ExecContext(ctx,
		`INSERT INTO sessions (id_hash, csrf_token, user_id, created_at, expires_at) VALUES (?, ?, ?, ?, ?)`,
		sess.IDHash, sess.CSRFToken, nullID(sess.UserID), s.now(), sess.ExpiresAt.UTC())
	return mapErr(err)
}

// GetSession returns a non-expired session by token hash.
func (s *Store) GetSession(ctx context.Context, idHash string) (Session, error) {
	var sess Session
	var uid sql.NullInt64
	err := s.db.R.QueryRowContext(ctx,
		`SELECT id_hash, csrf_token, user_id, created_at, expires_at FROM sessions WHERE id_hash = ? AND expires_at > ?`,
		idHash, s.now()).Scan(&sess.IDHash, &sess.CSRFToken, &uid, &sess.CreatedAt, &sess.ExpiresAt)
	sess.UserID = uid.Int64
	return sess, mapErr(err)
}

// DeleteSession removes a session (logout).
func (s *Store) DeleteSession(ctx context.Context, idHash string) error {
	_, err := s.db.W.ExecContext(ctx, `DELETE FROM sessions WHERE id_hash = ?`, idHash)
	return err
}

// DeleteExpiredSessions removes expired sessions and returns how many were removed.
func (s *Store) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	res, err := s.db.W.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, s.now())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
