package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Names inside the archive.
const (
	ManifestName = "manifest.json"
	DBName       = "agentflow.db"
	ReposName    = "repos"
	FormatName   = "copperforge-backup"
)

// Manifest describes an archive. It is the archive's first entry.
type Manifest struct {
	Format        string    `json:"format"`
	Version       int       `json:"version"`
	Created       time.Time `json:"created"`
	SchemaVersion int       `json:"schema_version"`
	Projects      int       `json:"repositories"`
}

// Source is what Export archives.
type Source struct {
	// DB is a consistent copy of the database, made before Export is
	// called (store.Snapshot) so a failure can still be reported.
	DB string
	// SchemaVersion is the database's newest migration.
	SchemaVersion int
	// ReposDir holds the project repositories (project-<id>.git).
	ReposDir string
	// LockRepo serialises with other operations on a project's repository
	// while it is copied (gitrepo.Manager.Hold). It returns the unlock.
	LockRepo func(projectID int64) func()
	// TempDir, when set, receives a copy of each repository made while its
	// lock is held, so the lock is not held while the archive streams to a
	// slow client. Without it the repository is archived under the lock.
	TempDir string
	// Now is the creation time; time.Now when nil.
	Now func() time.Time
}

var repoDir = regexp.MustCompile(`^project-([1-9][0-9]{0,18})\.git$`)

// Export writes src as a gzip-compressed tar archive, encrypted with
// passphrase, to w.
func Export(ctx context.Context, w io.Writer, passphrase string, src Source) error {
	ew, err := NewWriter(w, passphrase)
	if err != nil {
		return err
	}
	gz := gzip.NewWriter(ew)
	tw := tar.NewWriter(gz)
	if err := writeArchive(ctx, tw, src); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	return ew.Close()
}

func writeArchive(ctx context.Context, tw *tar.Writer, src Source) error {
	now := time.Now
	if src.Now != nil {
		now = src.Now
	}
	repos, err := listRepos(src.ReposDir)
	if err != nil {
		return err
	}
	m := Manifest{Format: FormatName, Version: 1, Created: now().UTC(), SchemaVersion: src.SchemaVersion, Projects: len(repos)}
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(b)), ModTime: m.Created, Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := tw.Write(b); err != nil {
		return err
	}
	if err := addFile(tw, src.DB, DBName); err != nil {
		return fmt.Errorf("database: %w", err)
	}
	for _, name := range repos {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, _ := strconv.ParseInt(repoDir.FindStringSubmatch(name)[1], 10, 64)
		if err := addRepo(ctx, tw, src, id, name); err != nil {
			return fmt.Errorf("repository %s: %w", name, err)
		}
	}
	return nil
}

func addRepo(ctx context.Context, tw *tar.Writer, src Source, id int64, name string) error {
	unlock := func() {}
	if src.LockRepo != nil {
		unlock = src.LockRepo(id)
	}
	dir := filepath.Join(src.ReposDir, name)
	if src.TempDir == "" {
		defer unlock()
		return addTree(ctx, tw, dir, ReposName+"/"+name)
	}
	cp := filepath.Join(src.TempDir, name)
	err := copyTree(dir, cp)
	unlock()
	defer os.RemoveAll(cp)
	if err != nil {
		return err
	}
	return addTree(ctx, tw, cp, ReposName+"/"+name)
}

// copyTree copies the regular files and directories under src to dst.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type().IsRegular():
			in, err := os.Open(p)
			if err != nil {
				return err
			}
			defer in.Close()
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, in); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
		return nil
	})
}

// listRepos returns the project repository directories, sorted.
func listRepos(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && repoDir.MatchString(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

func addFile(tw *tar.Writer, src, name string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: st.Size(), ModTime: st.ModTime(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, st.Size())
	return err
}

// addTree archives the regular files and directories under dir; anything
// else (symlinks, sockets) is skipped, since a restore accepts neither.
func addTree(ctx context.Context, tw *tar.Writer, dir, prefix string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		name := prefix
		if rel != "." {
			name += "/" + filepath.ToSlash(rel)
		}
		switch {
		case d.IsDir():
			return tw.WriteHeader(&tar.Header{Name: name + "/", Mode: 0o700, Typeflag: tar.TypeDir})
		case d.Type().IsRegular():
			return addFile(tw, p, name)
		}
		return nil
	})
}

// Limits bound what Extract writes.
type Limits struct {
	MaxBytes int64 // total size of all files
	MaxFiles int
}

// DefaultLimits are generous bounds against a damaged or hostile archive.
var DefaultLimits = Limits{MaxBytes: 64 << 30, MaxFiles: 2_000_000}

// Extract decrypts an archive from r into dir (which must be empty or
// missing) and returns its manifest. Only the manifest, the database and
// regular files and directories under repos/project-<id>.git/ are accepted;
// any other entry, a path that is not clean, or a missing manifest or
// database fails the whole extraction.
func Extract(ctx context.Context, r io.Reader, passphrase, dir string, lim Limits) (Manifest, error) {
	var m Manifest
	dr, err := NewReader(r, passphrase)
	if err != nil {
		return m, err
	}
	gz, err := gzip.NewReader(dr)
	if err != nil {
		if errors.Is(err, ErrDecrypt) {
			return m, err
		}
		return m, fmt.Errorf("damaged backup: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return m, err
	}
	tr := tar.NewReader(gz)
	var total int64
	files := 0
	sawManifest, sawDB := false, false
	for {
		if err := ctx.Err(); err != nil {
			return m, err
		}
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if errors.Is(err, ErrDecrypt) {
				return m, err
			}
			return m, fmt.Errorf("damaged backup: %w", err)
		}
		name := strings.TrimSuffix(h.Name, "/")
		if !sawManifest {
			if name != ManifestName || h.Typeflag != tar.TypeReg || h.Size > 1<<20 {
				return m, errors.New("not a Copperforge backup: the manifest is missing")
			}
			b, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return m, readErr(err)
			}
			if err := json.Unmarshal(b, &m); err != nil || m.Format != FormatName {
				return m, errors.New("not a Copperforge backup: unreadable manifest")
			}
			if m.Version != 1 {
				return m, fmt.Errorf("backup archive version %d is not supported by this Copperforge", m.Version)
			}
			sawManifest = true
			continue
		}
		if err := checkName(name, h.Typeflag); err != nil {
			return m, err
		}
		files++
		if files > lim.MaxFiles {
			return m, errors.New("backup has too many files")
		}
		target := filepath.Join(dir, filepath.FromSlash(name))
		if h.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return m, err
			}
			continue
		}
		if h.Size < 0 || total+h.Size > lim.MaxBytes {
			return m, errors.New("backup is larger than allowed")
		}
		total += h.Size
		if name == DBName {
			sawDB = true
		}
		if err := writeFile(tr, target, h.Size); err != nil {
			return m, err
		}
	}
	if !sawManifest || !sawDB {
		return m, errors.New("not a complete Copperforge backup: the database is missing")
	}
	// The gzip stream ends before the encrypted file's final chunk is
	// checked; drain it so a cut-off file is still refused.
	if _, err := io.Copy(io.Discard, dr); err != nil {
		return m, readErr(err)
	}
	return m, nil
}

func readErr(err error) error {
	if errors.Is(err, ErrDecrypt) {
		return err
	}
	return fmt.Errorf("damaged backup: %w", err)
}

// checkName accepts the database file and regular files and directories
// under repos/project-<id>.git, with clean slash-separated paths only.
func checkName(name string, typ byte) error {
	bad := fmt.Errorf("backup contains an unexpected entry %q", name)
	if typ != tar.TypeReg && typ != tar.TypeDir {
		return bad
	}
	if name == "" || name != path.Clean(name) || path.IsAbs(name) || strings.Contains(name, "\\") || strings.ContainsRune(name, 0) {
		return bad
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." || part == "." || part == "" {
			return bad
		}
	}
	if name == DBName {
		if typ != tar.TypeReg {
			return bad
		}
		return nil
	}
	if name == ReposName {
		if typ != tar.TypeDir {
			return bad
		}
		return nil
	}
	rest, ok := strings.CutPrefix(name, ReposName+"/")
	if !ok {
		return bad
	}
	top, _, _ := strings.Cut(rest, "/")
	if !repoDir.MatchString(top) {
		return bad
	}
	return nil
}

func writeFile(r io.Reader, target string, size int64) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	// O_EXCL: a duplicate entry must not overwrite an earlier one.
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.CopyN(f, r, size); err != nil {
		f.Close()
		return readErr(err)
	}
	return f.Close()
}
