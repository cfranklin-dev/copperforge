package store

import (
	"context"
	"path/filepath"
	"testing"

	"copperforge/internal/db"
)

func TestSnapshotFileDB(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := New(d)
	if err := s.SetSetting(ctx, "snap_probe", "yes"); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "copy.db")
	if err := s.Snapshot(ctx, out); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareRestore(ctx, out); err != nil {
		t.Fatal(err)
	}
	c, err := db.Open(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if v, ok, err := New(c).GetSetting(ctx, "snap_probe"); err != nil || !ok || v != "yes" {
		t.Fatalf("copy: %q %v %v", v, ok, err)
	}
}
