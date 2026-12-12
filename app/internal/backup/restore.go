package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Directories in the data directory used by a restore.
const (
	// StagingDir receives an upload while it is extracted and checked.
	StagingDir = "restore-staging"
	// PendingDir is a checked restore waiting for the next start.
	PendingDir = "restore-pending"
	// PreviousDir keeps the data a restore replaced (only the latest).
	PreviousDir = "restore-previous"

	// TempPrefix names the data directory's temporary export snapshots
	// (os.MkdirTemp patterns), removed by ApplyPending at start.
	TempPrefix = "backup-tmp-"

	// doneDir is a fully applied restore on its way out; renaming the
	// pending directory to it first means a crash while deleting can never
	// leave a half-deleted pending restore for the next start to apply.
	doneDir = "restore-done"

	applyingMarker = ".applying"
	movedMarker    = ".moved-old"
)

// oldItems are moved out of the data directory by ApplyPending. The WAL and
// shared-memory files must go with the database, or SQLite would replay the
// old instance's WAL onto the restored file.
var oldItems = []string{DBName, DBName + "-wal", DBName + "-shm", DBName + "-journal", ReposName}

// newItems are moved in from the pending restore.
var newItems = []string{DBName, ReposName}

// CheckDB checks (and may adjust) the extracted database before a restore is
// accepted; see db.PrepareRestore.
type CheckDB func(ctx context.Context, path string) error

// Import extracts an encrypted backup from r into the data directory's
// staging area, checks its database with check and, when everything is in
// order, leaves it as the pending restore that ApplyPending puts in place at
// the next start. Nothing in use is touched. A failed import leaves nothing
// behind; an earlier pending restore is replaced only by a good one.
func Import(ctx context.Context, r io.Reader, passphrase, dataDir string, lim Limits, check CheckDB) (Manifest, error) {
	staging := filepath.Join(dataDir, StagingDir)
	if err := os.RemoveAll(staging); err != nil {
		return Manifest{}, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(staging)
		}
	}()
	m, err := Extract(ctx, r, passphrase, staging, lim)
	if err != nil {
		return m, err
	}
	if check != nil {
		if err := check(ctx, filepath.Join(staging, DBName)); err != nil {
			return m, err
		}
	}
	pending := filepath.Join(dataDir, PendingDir)
	if err := os.RemoveAll(pending); err != nil {
		return m, err
	}
	if err := os.Rename(staging, pending); err != nil {
		return m, err
	}
	ok = true
	return m, nil
}

// Pending reports whether a checked restore waits for the next start.
func Pending(dataDir string) bool {
	_, err := os.Stat(filepath.Join(dataDir, PendingDir))
	return err == nil
}

// CancelPending drops a pending restore.
func CancelPending(dataDir string) error {
	return os.RemoveAll(filepath.Join(dataDir, PendingDir))
}

// ApplyPending puts a pending restore in place and removes leftovers of
// exports and imports a restart cut off. It must run before the
// database is opened. The replaced database and repositories are moved to
// PreviousDir (dropping an older copy there). It can be run again after a
// crash part-way through and finishes the same restore.
func ApplyPending(dataDir string) (bool, error) {
	os.RemoveAll(filepath.Join(dataDir, StagingDir)) // an upload cut off by a restart
	if leftovers, err := filepath.Glob(filepath.Join(dataDir, TempPrefix+"*")); err == nil {
		for _, p := range leftovers { // export snapshots cut off by a restart
			os.RemoveAll(p)
		}
	}
	os.RemoveAll(filepath.Join(dataDir, doneDir))
	pending := filepath.Join(dataDir, PendingDir)
	if _, err := os.Stat(pending); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	prev := filepath.Join(dataDir, PreviousDir)
	if !exists(filepath.Join(pending, applyingMarker)) {
		// Not started yet: it must hold a database, or applying it would
		// leave the instance empty. Import never leaves such a directory.
		if !exists(filepath.Join(pending, DBName)) {
			return false, fmt.Errorf("%s holds no database; remove it to start with the current data", PendingDir)
		}
		if err := os.RemoveAll(prev); err != nil {
			return false, err
		}
		if err := os.MkdirAll(prev, 0o700); err != nil {
			return false, err
		}
		if err := touch(filepath.Join(pending, applyingMarker)); err != nil {
			return false, err
		}
	}
	// Phase 1 moves only old items, so repeating it after a crash is safe;
	// the marker keeps phase 2's restored items from being moved out again.
	if !exists(filepath.Join(pending, movedMarker)) {
		for _, name := range oldItems {
			src, dst := filepath.Join(dataDir, name), filepath.Join(prev, name)
			if exists(src) && !exists(dst) {
				if err := os.Rename(src, dst); err != nil {
					return false, fmt.Errorf("move the current %s aside: %w", name, err)
				}
			}
		}
		if err := touch(filepath.Join(pending, movedMarker)); err != nil {
			return false, err
		}
	}
	for _, name := range newItems {
		src := filepath.Join(pending, name)
		if !exists(src) {
			continue
		}
		if err := os.Rename(src, filepath.Join(dataDir, name)); err != nil {
			return false, fmt.Errorf("move the restored %s in place: %w", name, err)
		}
	}
	done := filepath.Join(dataDir, doneDir)
	if err := os.Rename(pending, done); err != nil {
		return false, err
	}
	os.RemoveAll(done)
	return true, nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func touch(p string) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}
