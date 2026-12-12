package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pass = "correct horse battery"

func init() { logN = 10 } // fast key derivation in tests

func encrypt(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, pass)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func decrypt(enc []byte, passphrase string) ([]byte, error) {
	r, err := NewReader(bytes.NewReader(enc), passphrase)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestCryptRoundTrip(t *testing.T) {
	for _, n := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 7} {
		data := bytes.Repeat([]byte("abcdefg"), n/7+1)[:n]
		got, err := decrypt(encrypt(t, data), pass)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("size %d: err %v, equal %v", n, err, bytes.Equal(got, data))
		}
	}
}

func TestCryptRejects(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 2*chunkSize+100)
	enc := encrypt(t, data)
	if _, err := decrypt(enc, "wrong passphrase!"); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	// Cut at a chunk boundary: the last chunk left is not marked final.
	cut := enc[:headerSize+chunkSize+tagSize]
	if _, err := decrypt(cut, pass); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("truncated at boundary: %v", err)
	}
	if _, err := decrypt(enc[:len(enc)-5], pass); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("truncated: %v", err)
	}
	flipped := bytes.Clone(enc)
	flipped[headerSize+10] ^= 1
	if _, err := decrypt(flipped, pass); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("flipped byte: %v", err)
	}
	hdr := bytes.Clone(enc)
	hdr[len(magic)+5] ^= 1 // salt
	if _, err := decrypt(hdr, pass); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("edited header: %v", err)
	}
	// Swap the first two chunks.
	sw := bytes.Clone(enc)
	c := chunkSize + tagSize
	copy(sw[headerSize:], enc[headerSize+c:headerSize+2*c])
	copy(sw[headerSize+c:], enc[headerSize:headerSize+c])
	if _, err := decrypt(sw, pass); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("reordered: %v", err)
	}
	if _, err := NewReader(strings.NewReader("PK\x03\x04 not a backup at all, just some bytes"), pass); err == nil {
		t.Fatal("accepted a foreign file")
	}
	if _, err := NewWriter(io.Discard, "short"); err == nil {
		t.Fatal("accepted a short passphrase")
	}
}

func put(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExportImportApply(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	put(t, filepath.Join(src, "snap.db"), "new database")
	put(t, filepath.Join(src, "repos", "project-3.git", "HEAD"), "ref: refs/heads/main\n")
	put(t, filepath.Join(src, "repos", "project-3.git", "objects", "ab", "cdef"), "object")
	put(t, filepath.Join(src, "repos", "stray.txt"), "not a repo")
	if err := os.Symlink("/etc/passwd", filepath.Join(src, "repos", "project-3.git", "link")); err != nil {
		t.Fatal(err)
	}
	var locked []int64
	var buf bytes.Buffer
	tmp := t.TempDir()
	err := Export(ctx, &buf, pass, Source{DB: filepath.Join(src, "snap.db"), SchemaVersion: 51, ReposDir: filepath.Join(src, "repos"), TempDir: tmp,
		LockRepo: func(id int64) func() { locked = append(locked, id); return func() {} }})
	if err != nil {
		t.Fatal(err)
	}
	if len(locked) != 1 || locked[0] != 3 {
		t.Fatalf("locked %v", locked)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Fatalf("repository copies left in the temp dir: %v", left)
	}

	data := t.TempDir()
	put(t, filepath.Join(data, DBName), "old database")
	put(t, filepath.Join(data, DBName+"-wal"), "old wal")
	put(t, filepath.Join(data, "repos", "project-1.git", "HEAD"), "old")
	checked := ""
	m, err := Import(ctx, bytes.NewReader(buf.Bytes()), pass, data, DefaultLimits, func(_ context.Context, p string) error {
		checked = readFile(t, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != 51 || m.Projects != 1 || checked != "new database" {
		t.Fatalf("manifest %+v, checked %q", m, checked)
	}
	if !Pending(data) || readFile(t, filepath.Join(data, DBName)) != "old database" {
		t.Fatal("import touched live data or left no pending restore")
	}

	if ok, err := ApplyPending(data); err != nil || !ok {
		t.Fatalf("apply: %v %v", ok, err)
	}
	if readFile(t, filepath.Join(data, DBName)) != "new database" {
		t.Fatal("database not restored")
	}
	if _, err := os.Stat(filepath.Join(data, DBName+"-wal")); err == nil {
		t.Fatal("old WAL left beside the restored database")
	}
	if readFile(t, filepath.Join(data, "repos", "project-3.git", "objects", "ab", "cdef")) != "object" {
		t.Fatal("repository not restored")
	}
	for _, p := range []string{"repos/project-1.git", "repos/stray.txt", "repos/project-3.git/link"} {
		if _, err := os.Lstat(filepath.Join(data, p)); err == nil {
			t.Fatalf("%s should not be in the restored data", p)
		}
	}
	if readFile(t, filepath.Join(data, PreviousDir, DBName)) != "old database" ||
		readFile(t, filepath.Join(data, PreviousDir, DBName+"-wal")) != "old wal" ||
		readFile(t, filepath.Join(data, PreviousDir, "repos", "project-1.git", "HEAD")) != "old" {
		t.Fatal("old data not kept in restore-previous")
	}
	if Pending(data) {
		t.Fatal("pending restore left after apply")
	}
	if ok, err := ApplyPending(data); err != nil || ok {
		t.Fatalf("second apply: %v %v", ok, err)
	}
}

// A crash after the old data was moved aside and the database moved in
// must not move the restored repositories out on the next start.
func TestApplyResumes(t *testing.T) {
	data := t.TempDir()
	pending := filepath.Join(data, PendingDir)
	put(t, filepath.Join(pending, DBName), "new")
	put(t, filepath.Join(pending, "repos", "project-2.git", "HEAD"), "new repo")
	put(t, filepath.Join(pending, applyingMarker), "")
	put(t, filepath.Join(pending, movedMarker), "")
	put(t, filepath.Join(data, PreviousDir, DBName), "old")
	// The old instance had no repos dir; the restored one was half moved:
	// the database is in place, the repositories are still pending.
	if err := os.Rename(filepath.Join(pending, DBName), filepath.Join(data, DBName)); err != nil {
		t.Fatal(err)
	}
	if ok, err := ApplyPending(data); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if readFile(t, filepath.Join(data, DBName)) != "new" || readFile(t, filepath.Join(data, "repos", "project-2.git", "HEAD")) != "new repo" ||
		readFile(t, filepath.Join(data, PreviousDir, DBName)) != "old" {
		t.Fatal("resumed apply left the wrong data")
	}
}

func TestImportFailures(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	put(t, filepath.Join(src, "snap.db"), "db")
	var buf bytes.Buffer
	if err := Export(ctx, &buf, pass, Source{DB: filepath.Join(src, "snap.db"), ReposDir: filepath.Join(src, "none")}); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), "not the passphrase", data, DefaultLimits, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()[:buf.Len()-1]), pass, data, DefaultLimits, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("truncated: %v", err)
	}
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), pass, data, DefaultLimits, func(context.Context, string) error {
		return errors.New("newer schema")
	}); err == nil || err.Error() != "newer schema" {
		t.Fatalf("check: %v", err)
	}
	if Pending(data) {
		t.Fatal("a failed import left a pending restore")
	}
	if _, err := os.Stat(filepath.Join(data, StagingDir)); err == nil {
		t.Fatal("a failed import left its staging directory")
	}
}

// craft encrypts a hand-made archive whose entries follow a valid manifest.
func craft(t *testing.T, entries func(tw *tar.Writer)) []byte {
	t.Helper()
	var raw bytes.Buffer
	gz := gzip.NewWriter(&raw)
	tw := tar.NewWriter(gz)
	man := []byte(`{"format":"copperforge-backup","version":1}`)
	tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(man)), Typeflag: tar.TypeReg})
	tw.Write(man)
	entries(tw)
	tw.Close()
	gz.Close()
	return encrypt(t, raw.Bytes())
}

func reg(tw *tar.Writer, name, body string) {
	tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
	tw.Write([]byte(body))
}

func TestExtractRejectsEntries(t *testing.T) {
	cases := map[string]func(tw *tar.Writer){
		"traversal":  func(tw *tar.Writer) { reg(tw, DBName, "db"); reg(tw, "repos/project-1.git/../../evil", "x") },
		"absolute":   func(tw *tar.Writer) { reg(tw, DBName, "db"); reg(tw, "/etc/evil", "x") },
		"other top":  func(tw *tar.Writer) { reg(tw, DBName, "db"); reg(tw, "coppersmith/bin", "x") },
		"bad repo":   func(tw *tar.Writer) { reg(tw, DBName, "db"); reg(tw, "repos/other/HEAD", "x") },
		"duplicate":  func(tw *tar.Writer) { reg(tw, DBName, "db"); reg(tw, DBName, "again") },
		"missing db": func(tw *tar.Writer) { reg(tw, "repos/project-1.git/HEAD", "x") },
		"symlink": func(tw *tar.Writer) {
			reg(tw, DBName, "db")
			tw.WriteHeader(&tar.Header{Name: "repos/project-1.git/x", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink})
		},
		"hardlink": func(tw *tar.Writer) {
			reg(tw, DBName, "db")
			tw.WriteHeader(&tar.Header{Name: "repos/project-1.git/x", Linkname: DBName, Typeflag: tar.TypeLink})
		},
	}
	for name, entries := range cases {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			if _, err := Extract(context.Background(), bytes.NewReader(craft(t, entries)), pass, dir, DefaultLimits); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	t.Run("size limit", func(t *testing.T) {
		enc := craft(t, func(tw *tar.Writer) { reg(tw, DBName, strings.Repeat("x", 100)) })
		if _, err := Extract(context.Background(), bytes.NewReader(enc), pass, t.TempDir(), Limits{MaxBytes: 50, MaxFiles: 10}); err == nil {
			t.Fatal("accepted")
		}
	})
}

// A pending directory that never got a database (or lost it) must not move
// the live data out.
func TestApplyRefusesEmptyPending(t *testing.T) {
	data := t.TempDir()
	put(t, filepath.Join(data, DBName), "live")
	put(t, filepath.Join(data, "repos", "project-1.git", "HEAD"), "live repo")
	if err := os.MkdirAll(filepath.Join(data, PendingDir, "repos"), 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, err := ApplyPending(data); err == nil || ok {
		t.Fatalf("applied an empty restore: %v %v", ok, err)
	}
	if readFile(t, filepath.Join(data, DBName)) != "live" || readFile(t, filepath.Join(data, "repos", "project-1.git", "HEAD")) != "live repo" {
		t.Fatal("live data moved")
	}
	// A finished restore whose cleanup was cut off is just removed.
	if err := os.RemoveAll(filepath.Join(data, PendingDir)); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(data, doneDir, "repos", "x"), "leftover")
	if ok, err := ApplyPending(data); err != nil || ok {
		t.Fatal(ok, err)
	}
	if _, err := os.Stat(filepath.Join(data, doneDir)); err == nil {
		t.Fatal("leftover of a finished restore kept")
	}
}
