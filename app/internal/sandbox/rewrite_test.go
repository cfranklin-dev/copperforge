package sandbox

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestRewriteTar checks that uploads land below the workspace owned by the
// sandbox's user, with parent directories created first, and that entries
// escaping the workspace or of other types are refused or dropped.
func TestRewriteTar(t *testing.T) {
	var in bytes.Buffer
	tw := tar.NewWriter(&in)
	_ = tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "src/app/main.go", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2, Uid: 0})
	_, _ = tw.Write([]byte("hi"))
	_ = tw.WriteHeader(&tar.Header{Name: "run.sh", Typeflag: tar.TypeReg, Mode: 0o4755, Size: 0})
	_ = tw.WriteHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "src/app/main.go"})
	_ = tw.WriteHeader(&tar.Header{Name: "dev", Typeflag: tar.TypeChar})
	_ = tw.Close()
	var out bytes.Buffer
	if err := rewriteTar(&in, &out, 1000, 1001); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&out)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Uid != 1000 || h.Gid != 1001 {
			t.Errorf("%s owned by %d:%d", h.Name, h.Uid, h.Gid)
		}
		if h.Name == "workspace/run.sh" && h.Mode != 0o755 {
			t.Errorf("setuid bit kept: %o", h.Mode)
		}
		names = append(names, h.Name)
	}
	want := "workspace/ workspace/src/ workspace/src/app/ workspace/src/app/main.go workspace/run.sh workspace/link"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("entries\n%s\nwant\n%s", got, want)
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "a/../../b"} {
		var in bytes.Buffer
		tw := tar.NewWriter(&in)
		_ = tw.WriteHeader(&tar.Header{Name: bad, Typeflag: tar.TypeReg, Mode: 0o644})
		_ = tw.Close()
		if err := rewriteTar(&in, io.Discard, 0, 0); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestPullRef(t *testing.T) {
	for in, want := range map[string]string{
		"node":                 "node:latest",
		"node:22":              "node:22",
		"localhost:5000/app":   "localhost:5000/app:latest",
		"localhost:5000/app:1": "localhost:5000/app:1",
		"golang@sha256:abc":    "golang@sha256:abc",
	} {
		if got := pullRef(in); got != want {
			t.Errorf("pullRef(%q) = %q, want %q", in, got, want)
		}
	}
}
