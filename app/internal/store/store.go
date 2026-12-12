// Package store implements typed data access on top of the SQLite database.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"copperforge/internal/db"
)

var (
	// ErrNotFound is returned when a row does not exist.
	ErrNotFound = errors.New("not found")
	// ErrConflict is returned when a uniqueness constraint is violated.
	ErrConflict = errors.New("already exists")
	// ErrInUse is returned when a row cannot be deleted because others reference it.
	ErrInUse = errors.New("in use")
)

// Store provides data access. Writes go through the single-connection writer
// pool; reads use the reader pool.
type Store struct {
	db  *db.DB
	now func() time.Time
}

// New returns a Store backed by d.
func New(d *db.DB) *Store {
	return &Store{db: d, now: func() time.Time { return time.Now().UTC() }}
}

// DB exposes the underlying database (for health checks).
func (s *Store) DB() *db.DB { return s.db }

// Ping verifies the database is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.db.R.PingContext(ctx) }

// txExec is the subset of *sql.Tx used by store transactions.
type txExec = *sql.Tx

// tx runs fn inside a write transaction.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// mapErr converts driver errors into store sentinel errors.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "UNIQUE constraint failed"):
		return ErrConflict
	case strings.Contains(msg, "FOREIGN KEY constraint failed"):
		return ErrInUse
	}
	return err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullTime(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time.UTC()
	return &v
}

func affected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// Snapshot writes a consistent copy of the whole database to path (which
// must not exist), for backups (issue #124); see db.DB.Snapshot.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	if err := s.db.Snapshot(ctx, path); err != nil {
		return fmt.Errorf("snapshot database: %w", err)
	}
	return nil
}
