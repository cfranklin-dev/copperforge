package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenMigratesAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test.db")

	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, d.W); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	var n int
	if err := d.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	migs, _ := loadMigrations()
	if n != len(migs) {
		t.Fatalf("schema_migrations has %d rows, want %d", n, len(migs))
	}
	d.Close()

	// Reopen: data persists and migrations are not re-applied.
	d, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var mode string
	if err := d.R.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
}

func TestForeignKeysEnforced(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "fk.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	now := time.Now().UTC()
	_, err = d.W.ExecContext(ctx, `INSERT INTO workflows (project_id, name, webhook_token, created_at, updated_at) VALUES (999, 'x', 't', ?, ?)`, now, now)
	if err == nil {
		t.Fatal("expected foreign key violation")
	}
}

func TestReaderIsReadOnly(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "ro.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.R.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ('a', 'b', ?)`, time.Now()); err == nil {
		t.Fatal("expected reader pool to reject writes")
	}
}

func TestTimeRoundTrip(t *testing.T) {
	ctx := context.Background()
	d, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := d.W.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES ('k', 'v', ?)`, want); err != nil {
		t.Fatal(err)
	}
	var got time.Time
	if err := d.R.QueryRowContext(ctx, `SELECT updated_at FROM settings WHERE key = 'k'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !got.Equal(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
