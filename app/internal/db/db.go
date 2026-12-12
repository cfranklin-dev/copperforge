// Package db opens the SQLite database and applies schema migrations.
//
// Two connection pools are used against the same file:
//   - W: a single connection for all writes. SQLite allows one writer at a
//     time; funnelling writes through one connection (with BEGIN IMMEDIATE)
//     avoids SQLITE_BUSY between the web handlers and the run engine.
//   - R: several connections for reads, which WAL mode lets run concurrently
//     with the writer.
package db

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver (pure Go, no CGO)
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// DB bundles the writer and reader pools.
type DB struct {
	W *sql.DB
	R *sql.DB

	path string // the database file; "" for OpenMemory
}

// Open opens (creating if needed) the database at path and runs migrations.
// Use ":memory:" only through OpenMemory, since separate pools would not share it.
func Open(ctx context.Context, path string) (*DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	w, err := sql.Open("sqlite", dsn(abs, true))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	w.SetConnMaxLifetime(0)

	r, err := sql.Open("sqlite", dsn(abs, false))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(8)

	d := &DB{W: w, R: r, path: abs}
	if err := d.ping(ctx); err != nil {
		d.Close()
		return nil, err
	}
	if err := Migrate(ctx, w); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// OpenMemory returns a private in-memory database (for tests). Reads and
// writes share one connection because in-memory databases are per-connection.
func OpenMemory(ctx context.Context) (*DB, error) {
	conn, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	conn.SetMaxOpenConns(1)
	conn.SetConnMaxLifetime(0)
	if err := Migrate(ctx, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return &DB{W: conn, R: conn}, nil
}

func dsn(path string, writer bool) string {
	q := url.Values{}
	// Pragmas are applied on every new connection by the driver.
	q.Add("_pragma", "busy_timeout(10000)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if writer {
		q.Set("_txlock", "immediate")
	} else {
		q.Add("_pragma", "query_only(1)")
	}
	return "file:" + path + "?" + q.Encode()
}

func (d *DB) ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := d.W.PingContext(ctx); err != nil {
		return fmt.Errorf("open database (writer): %w", err)
	}
	if err := d.R.PingContext(ctx); err != nil {
		return fmt.Errorf("open database (reader): %w", err)
	}
	return nil
}

// Close closes both pools.
func (d *DB) Close() error {
	var first error
	if d.R != nil && d.R != d.W {
		first = d.R.Close()
	}
	if d.W != nil {
		if err := d.W.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

type migration struct {
	version int
	name    string
	sql     string
}

func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []migration
	for _, e := range entries {
		name := e.Name()
		prefix, _, ok := strings.Cut(name, "_")
		if !ok || !strings.HasSuffix(name, ".sql") {
			return nil, fmt.Errorf("migration %q must be named NNNN_description.sql", name)
		}
		v, err := strconv.Atoi(prefix)
		if err != nil {
			return nil, fmt.Errorf("migration %q: bad version: %w", name, err)
		}
		body, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		out = append(out, migration{version: v, name: name, sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i := 1; i < len(out); i++ {
		if out[i].version == out[i-1].version {
			return nil, fmt.Errorf("duplicate migration version %d", out[i].version)
		}
	}
	return out, nil
}

// Migrate applies every embedded migration not yet recorded in
// schema_migrations, each inside its own transaction. It is idempotent.
func Migrate(ctx context.Context, w *sql.DB) error {
	if _, err := w.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		name       TEXT NOT NULL,
		applied_at DATETIME NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	migs, err := loadMigrations()
	if err != nil {
		return err
	}
	for _, m := range migs {
		var n int
		if err := w.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, m.version).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		tx, err := w.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, m.sql); err != nil {
			tx.Rollback()
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
			m.version, m.name, time.Now().UTC()); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// LatestVersion returns the newest migration this build knows.
func LatestVersion() (int, error) {
	migs, err := loadMigrations()
	if err != nil {
		return 0, err
	}
	v := 0
	for _, m := range migs {
		v = max(v, m.version)
	}
	return v, nil
}

// PrepareRestore checks a database file taken from a backup (issue #124)
// before it may replace the live one: it must pass SQLite's integrity check
// and must not come from a newer Copperforge (an older schema is migrated
// when it is opened). It also ends every session stored in it, so logins
// from the backed-up instance do not come back with it.
func PrepareRestore(ctx context.Context, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	conn, err := sql.Open("sqlite", "file:"+abs+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	var res string
	if err := conn.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&res); err != nil {
		return fmt.Errorf("the backup's database cannot be read: %w", err)
	}
	if res != "ok" {
		return fmt.Errorf("the backup's database is damaged: %s", res)
	}
	var v sql.NullInt64
	if err := conn.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&v); err != nil {
		return fmt.Errorf("the backup's database is not a Copperforge database: %w", err)
	}
	latest, err := LatestVersion()
	if err != nil {
		return err
	}
	if int(v.Int64) > latest {
		return fmt.Errorf("the backup comes from a newer Copperforge (database version %d, this one knows %d); upgrade first", v.Int64, latest)
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA journal_mode=DELETE`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `DELETE FROM sessions`); err != nil {
		return fmt.Errorf("clear the backup's sessions: %w", err)
	}
	return nil
}

// Snapshot writes a consistent copy of the database to dst (which must not
// exist) with VACUUM INTO (backups, issue #124). It uses a connection of its
// own: the reader pool is query-only, which SQLite treats as forbidding
// VACUUM INTO, and the single writer would hold up every write meanwhile.
// In WAL mode the copy only needs a read transaction.
func (d *DB) Snapshot(ctx context.Context, dst string) error {
	if d.path == "" {
		_, err := d.W.ExecContext(ctx, `VACUUM INTO ?`, dst)
		return err
	}
	conn, err := sql.Open("sqlite", "file:"+d.path+"?_pragma=busy_timeout(10000)")
	if err != nil {
		return err
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	_, err = conn.ExecContext(ctx, `VACUUM INTO ?`, dst)
	return err
}
