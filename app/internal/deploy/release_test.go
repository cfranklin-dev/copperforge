package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"
	"time"

	"copperforge/internal/compose"
)

func testArchive(t *testing.T, entries map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	for name, target := range links {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777}); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func archiveFiles(t *testing.T, data []byte) map[string]string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		out[h.Name] = string(b)
	}
}

// TestReleaseComposeFiles: a release without compiled files gets the
// template's (replacing stale ones of the same names), one with them is
// recognised, and a repository mount through a symlink is refused.
func TestReleaseComposeFiles(t *testing.T) {
	tmpl := compose.FromLegacy("static_docker", 0, 8080, 0, false, 0)
	files, err := compose.Compile(tmpl, "site")
	if err != nil {
		t.Fatal(err)
	}
	data := testArchive(t, map[string]string{"index.html": "hi", compose.DevFile: "stale"}, nil)
	has, links, err := releaseFiles(data)
	if err != nil || has || len(links) != 0 {
		t.Fatalf("before: %v %v %v", has, links, err)
	}
	out, err := withComposeFiles(data, files, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	got := archiveFiles(t, out)
	if got["index.html"] != "hi" || got[compose.BaseFile] != files.Base || got[compose.DevFile] != files.Dev || got[compose.ProdFile] != files.Prod {
		t.Fatalf("files: %v", got)
	}
	if has, _, _ := releaseFiles(out); !has {
		t.Fatal("compose files not found")
	}
	if same, err := sameComposeFiles(out, files); !same || err != nil {
		t.Fatalf("same: %v %v", same, err)
	}
	// A tampered file, extra files or a symlinked folder: replaced.
	tampered := testArchive(t, map[string]string{compose.BaseFile: "services:\n  x:\n    network_mode: host\n", compose.DevFile: files.Dev, compose.ProdFile: files.Prod,
		compose.Dir + "/compose.override.yaml": "x"}, nil)
	if same, _ := sameComposeFiles(tampered, files); same {
		t.Fatal("a tampered file passed as the template's")
	}
	out, _ = withComposeFiles(tampered, files, nil, time.Now())
	if got := archiveFiles(t, out); got[compose.BaseFile] != files.Base || len(got) != 4 {
		t.Fatalf("tampered release: %v", got)
	}
	linked := testArchive(t, map[string]string{"index.html": "hi"}, map[string]string{compose.Dir: "/home/coppersmith/postgres"})
	out, _ = withComposeFiles(linked, files, nil, time.Now())
	if _, links, _ := releaseFiles(out); links[compose.Dir] {
		t.Fatal("the symlinked compose folder stayed")
	}
	if portsEnv(tmpl, "prod") != "8080/tcp" {
		t.Fatalf("ports %q", portsEnv(tmpl, "prod"))
	}

	tmpl.Services[0].Mounts = []compose.Mount{{Kind: compose.MountRepo, Source: "public/assets", Target: "/srv"}}
	_, links, err = releaseFiles(testArchive(t, map[string]string{"x": "y"}, map[string]string{"public": "/home/coppersmith/postgres"}))
	if err != nil {
		t.Fatal(err)
	}
	if bad := symlinkedMount(tmpl, links); !strings.Contains(bad, "public is a symlink") {
		t.Fatalf("symlinked mount: %q", bad)
	}
	if bad := symlinkedMount(tmpl, map[string]bool{"other": true}); bad != "" {
		t.Fatalf("false alarm: %q", bad)
	}
}
