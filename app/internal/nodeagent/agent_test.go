package nodeagent

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseOSRelease(t *testing.T) {
	r := ParseOSRelease("PRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\nID=debian\nVERSION_ID=\"12\"\n")
	if r.ID != "debian" || r.VersionID != "12" || r.PrettyName != "Debian GNU/Linux 12 (bookworm)" || !r.Supported() {
		t.Fatalf("debian: %+v", r)
	}
	if !ParseOSRelease("ID=pop\nID_LIKE=\"ubuntu debian\"\n").Supported() {
		t.Fatal("an Ubuntu derivative is supported")
	}
	if ParseOSRelease("ID=fedora\n").Supported() {
		t.Fatal("Fedora is not supported")
	}
}

func TestParseProc(t *testing.T) {
	total, avail := ParseMeminfo("MemTotal:        2000 kB\nMemFree:  10 kB\nMemAvailable:    1000 kB\n")
	if total != 2000*1024 || avail != 1000*1024 {
		t.Fatalf("meminfo %d %d", total, avail)
	}
	if ParseUptime("12345.67 999.0\n") != 12345 || ParseUptime("") != 0 {
		t.Fatal("uptime")
	}
}

func TestKeyAndConfig(t *testing.T) {
	d := Dir(filepath.Join(t.TempDir(), "etc"))
	k1, err := d.Key()
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := d.Key()
	if !k1.Equal(k2) {
		t.Fatal("the key changed between loads")
	}
	if st, _ := os.Stat(d.keyPath()); st.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", st.Mode())
	}
	if err := d.SaveConfig(Config{URL: "https://forge.example.com", NodeID: 3}); err != nil {
		t.Fatal(err)
	}
	if c, err := d.LoadConfig(); err != nil || c.NodeID != 3 {
		t.Fatalf("config %+v %v", c, err)
	}
	if ValidURL("https://u:p@x.example") == nil || ValidURL("ftp://x") == nil || ValidURL("https://x.example/?q=1") == nil { // pragma: allowlist secret
		t.Fatal("bad URLs accepted")
	}
}

func TestInstallUpdate(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{BinaryPath: filepath.Join(dir, "coppersmith")}
	_ = os.WriteFile(a.BinaryPath, []byte("old"), 0o755)
	if err := a.installUpdate(context.Background(), strings.NewReader("new"), make([]byte, 32), "v2"); err == nil {
		t.Fatal("a binary with the wrong checksum was installed")
	}
	sum := sha256.Sum256([]byte("new"))
	a.Smoke = func(_ context.Context, path, version string) error { return errors.New("crashes") }
	if err := a.installUpdate(context.Background(), strings.NewReader("new"), sum[:], "v2"); err == nil {
		t.Fatal("a binary that fails the smoke test was installed")
	}
	if b, _ := os.ReadFile(a.BinaryPath); string(b) != "old" {
		t.Fatal("the old binary was replaced after a failed check")
	}
	a.Smoke = func(_ context.Context, path, version string) error {
		if version != "v2" {
			return errors.New("wrong version")
		}
		return nil
	}
	if err := a.installUpdate(context.Background(), strings.NewReader("new"), sum[:], "v2"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(a.BinaryPath); string(b) != "new" {
		t.Fatal("not installed")
	}
	if b, _ := os.ReadFile(a.BinaryPath + ".prev"); string(b) != "old" {
		t.Fatal("the previous binary was not kept for rollback")
	}
	a.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	a.forgetPrevious()
	if _, err := os.Stat(a.BinaryPath + ".prev"); !os.IsNotExist(err) {
		t.Fatal("rollback copy kept after a successful connect")
	}
}

func TestEnsureUnits(t *testing.T) {
	dir := t.TempDir()
	var calls int
	a := &Agent{UnitPath: filepath.Join(dir, "a.service"), RollbackUnitPath: filepath.Join(dir, "b.service"),
		Exec: func(context.Context, string, ...string) error { calls++; return nil }}
	if changed, err := a.EnsureUnits(context.Background()); err != nil || !changed || calls != 1 {
		t.Fatalf("first write: %v %v %d", changed, err, calls)
	}
	if changed, _ := a.EnsureUnits(context.Background()); changed || calls != 1 {
		t.Fatal("unchanged units rewritten")
	}
	b, _ := os.ReadFile(a.UnitPath)
	if !strings.Contains(string(b), "OnFailure=coppersmith-rollback.service") || !strings.Contains(string(b), "Restart=on-failure") ||
		!strings.Contains(string(b), "SuccessExitStatus=3") || !strings.Contains(string(b), "RestartForceExitStatus=3") {
		t.Fatalf("unit:\n%s", b)
	}
}

func TestUninstallStopsServiceFromCLI(t *testing.T) {
	dir := t.TempDir()
	var calls []string
	a := &Agent{Dir: Dir(filepath.Join(dir, "etc")), BinaryPath: filepath.Join(dir, "bin"), UnitPath: filepath.Join(dir, "unit"),
		Exec: func(_ context.Context, name string, args ...string) error {
			calls = append(calls, name+" "+strings.Join(args, " "))
			return nil
		}}
	for _, p := range []string{a.BinaryPath, a.UnitPath} {
		_ = os.WriteFile(p, []byte("x"), 0o644)
	}
	if err := a.Uninstall(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ";") != "systemctl disable --now coppersmith.service;systemctl daemon-reload" {
		t.Fatalf("calls %v", calls)
	}
	for _, p := range []string{a.BinaryPath, a.UnitPath} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", p)
		}
	}
	calls = nil
	_ = a.Uninstall(context.Background(), false)
	if calls[0] != "systemctl disable coppersmith.service" {
		t.Fatalf("self-uninstall must not stop its own unit first: %v", calls)
	}
}
