package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
)

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "missing"
	}
	return string(b)
}

func TestEnvScriptsStatic(t *testing.T) {
	for name, s := range map[string]string{"deploy": NodeComposeCommand, "apply": EnvApplyScript, "read": EnvReadScript} {
		c := exec.Command("sh", "-n")
		c.Stdin = strings.NewReader(s + "\n")
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("%s: %v %s", name, err, out)
		}
		if len(s) > nodeproto.MaxScript {
			t.Errorf("%s: %d bytes do not fit an app exec", name, len(s))
		}
	}
	if !ReservedAppDir(EnvDir(3, "prod")) || !nodeproto.ValidAppDir(EnvDir(3, "prod")) {
		t.Fatal("the directory must be valid and reserved")
	}
}

// TestReleaseCarriesEnv: the saved .env travels beside the compose files,
// readable by its owner only, and replaces whatever the commit has there.
func TestReleaseCarriesEnv(t *testing.T) {
	repo := &fakeRepos{extra: map[string]string{EnvStaged: "FROM=commit\n"}}
	data, _ := repo.Tarball(t.Context(), 1, testCommit)
	body := "KEY=saved\n"
	for _, env := range []*string{nil, &body} {
		out, err := withComposeFiles(data, compose.Files{}, env, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		zr, _ := gzip.NewReader(bytes.NewReader(out))
		tr := tar.NewReader(zr)
		var found []string
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if h.Name == EnvStaged {
				b, _ := io.ReadAll(tr)
				found = append(found, string(b))
				if h.Mode != 0o600 {
					t.Errorf("mode %o", h.Mode)
				}
			}
		}
		if (env == nil && len(found) != 0) || (env != nil && (len(found) != 1 || found[0] != body)) {
			t.Fatalf("env %v: %q", env != nil, found)
		}
	}
}

func TestDeployPlacesEnv(t *testing.T) {
	n := newDBNode(t)
	writeFile(t, filepath.Join(n.app, ".env"), "OLD=1\n")
	writeFile(t, filepath.Join(n.app, EnvStaged), "KEY=new\nPGUSER=mine\n")
	out, _, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_COMMIT="+testCommit, "COPPERFORGE_DB_MAJOR=18")
	if code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if got := readFile(filepath.Join(n.app, ".env")); got != "KEY=new\nPGUSER=mine\n" {
		t.Fatalf(".env %q", got)
	}
	if readFile(filepath.Join(n.app, EnvStaged)) != "missing" {
		t.Fatal("the staged copy is still there")
	}
	if app := n.file("app.env"); !strings.HasPrefix(app, "KEY=new\nDATABASE_URL=") {
		t.Fatalf("app.env %q", app)
	}
	// Without a saved file the node's own stays.
	if out, _, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_COMMIT="+testCommit, "COPPERFORGE_DB_MAJOR=18"); code != 0 || !strings.HasPrefix(readFile(filepath.Join(n.app, ".env")), "KEY=new") {
		t.Fatalf("%d %s", code, out)
	}
}

func TestEnvApplyScript(t *testing.T) {
	n := newDBNode(t)
	stage := filepath.Join(n.home, "apps", EnvDir(3, "prod"))
	apply := func(content string, env ...string) (string, string, int) {
		writeFile(t, filepath.Join(stage, "app.env"), content)
		out, calls, code := n.run(t, EnvApplyScript, stage, []string{"coolpw"}, env...)
		if readFile(filepath.Join(stage, "app.env")) != "missing" {
			t.Fatal("the file was left in the staging directory")
		}
		return out, calls, code
	}
	if out, _, code := apply("KEY=1\n"); code == 0 || !strings.Contains(out, "deploy the app first") {
		t.Fatalf("no release: %d %s", code, out)
	}
	writeFile(t, filepath.Join(n.app, ".env"), "KEY=0\n")
	if out, _, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_COMMIT="+testCommit, "COPPERFORGE_DB_MAJOR=18"); code != 0 {
		t.Fatalf("deploy: %d %s", code, out)
	}
	out, calls, code := apply("KEY=1\n")
	if code != 0 || !strings.Contains(calls, "up -d --no-build") || strings.Contains(calls, " build\n") {
		t.Fatalf("%d %s\n%s", code, out, calls)
	}
	if readFile(filepath.Join(n.app, ".env")) != "KEY=1\n" || !strings.HasPrefix(n.file("app.env"), "KEY=1\nDATABASE_URL=") {
		t.Fatalf(".env %q app.env %q", readFile(filepath.Join(n.app, ".env")), n.file("app.env"))
	}
	if strings.TrimSpace(readFile(filepath.Join(n.app, ReleaseFile))) != testCommit {
		t.Fatal("the release marker changed")
	}
	if strings.Contains(out+calls, "KEY=1") {
		t.Fatal("a value reached the output or a command line")
	}

	// Compose refuses the new file: the old one comes back.
	writeFile(t, filepath.Join(n.state, "fail-up"), "")
	out, calls, code = apply("KEY=2\n")
	if code == 0 || !strings.Contains(out, "putting the previous one back") || strings.Count(calls, "up -d --no-build") != 2 {
		t.Fatalf("%d %s\n%s", code, out, calls)
	}
	if readFile(filepath.Join(n.app, ".env")) != "KEY=1\n" || !strings.HasPrefix(n.file("app.env"), "KEY=1\n") {
		t.Fatalf("not put back: %q", readFile(filepath.Join(n.app, ".env")))
	}
}

func TestEnvReadScript(t *testing.T) {
	n := newDBNode(t)
	read := func() (string, int) {
		out, _, code := n.run(t, EnvReadScript, n.home, []string{"coolpw"})
		return out, code
	}
	file := filepath.Join(n.app, ".env")
	if _, code := read(); code != envReadNone {
		t.Fatalf("missing: %d", code)
	}
	body := "A='x y'\n# é\n" + strings.Repeat("B=1234567890\n", 400)
	writeFile(t, file, body)
	out, code := read()
	if b, err := base64.StdEncoding.DecodeString(out); code != 0 || err != nil || string(b) != body {
		t.Fatalf("%d %v %.80q", code, err, out)
	}
	writeFile(t, file, strings.Repeat("x", 33<<10))
	if _, code := read(); code != envReadBig {
		t.Fatalf("big: %d", code)
	}
	_ = os.Remove(file)
	_ = os.Symlink("/etc/passwd", file)
	if out, code := read(); code != envReadNoFile || out != "" {
		t.Fatalf("symlink: %d %s", code, out)
	}
}
