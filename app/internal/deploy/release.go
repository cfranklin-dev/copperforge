package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"copperforge/internal/compose"
)

// Releases and container templates (issue #143). The compose files the
// node runs come from the deployed commit (.copperforge/, committed when
// the template is saved), so they are versioned and promoted with the
// code. A commit from before its project's template was committed has
// none: the release then carries the files compiled from the current
// template, and the log says so.

// releaseFiles inspects a release archive (gzip-compressed tar): whether
// it holds the compiled compose files, and every symlink by path.
func releaseFiles(data []byte) (hasCompose bool, links map[string]bool, err error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return false, nil, err
	}
	tr := tar.NewReader(zr)
	links = map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, nil, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		switch {
		case h.Typeflag == tar.TypeSymlink:
			links[name] = true
		case name == compose.BaseFile && h.Typeflag == tar.TypeReg:
			hasCompose = true
		}
	}
	return hasCompose, links, nil
}

// inComposeDir reports whether an archive entry is compose.Dir or under it.
func inComposeDir(name string) bool {
	name = strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	return name == compose.Dir || strings.HasPrefix(name, compose.Dir+"/")
}

// sameComposeFiles reports whether the archive holds exactly the compiled
// files as regular files.
func sameComposeFiles(data []byte, files compose.Files) (bool, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	tr := tar.NewReader(zr)
	want, seen := files.Map(), 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return seen == len(want), nil
		}
		if err != nil {
			return false, err
		}
		name := strings.TrimPrefix(h.Name, "./")
		body, ok := want[name]
		if !ok {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return false, nil
		}
		b, err := io.ReadAll(io.LimitReader(tr, int64(len(body))+1))
		if err != nil {
			return false, err
		}
		if string(b) != body {
			return false, nil
		}
		seen++
	}
}

// withComposeFiles returns the archive with compose.Dir replaced by a
// fresh folder holding only the compiled files: whatever the commit has
// there (other files, a symlink in place of the folder) is dropped. env,
// unless nil, is the app's .env (issue #183): it travels as EnvStaged,
// because the agent puts the previous release's .env over the new one's,
// and the deploy script moves it into place.
func withComposeFiles(data []byte, files compose.Files, env *string, when time.Time) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := files.Map()
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if inComposeDir(h.Name) {
			continue
		}
		if err := tw.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return nil, err
		}
	}
	if err := tw.WriteHeader(&tar.Header{Name: compose.Dir + "/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: when, Format: tar.FormatPAX}); err != nil {
		return nil, err
	}
	names := []string{compose.BaseFile, compose.DevFile, compose.ProdFile}
	if env != nil {
		add[EnvStaged] = *env
		names = append(names, EnvStaged)
	}
	for _, name := range names {
		body, mode := add[name], int64(0o644)
		if name == EnvStaged {
			mode = 0o600
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body)), ModTime: when, Format: tar.FormatPAX}); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// symlinkedMount names a repository mount of t whose source path (or a
// folder on the way to it) is a symlink in the release: Docker would
// follow it on the node, outside the app directory, so such a mount is
// refused ("" = none).
func symlinkedMount(t compose.Template, links map[string]bool) string {
	for _, s := range t.Services {
		for _, m := range s.Mounts {
			if m.Kind != compose.MountRepo || m.Source == "." {
				continue
			}
			parts := strings.Split(m.Source, "/")
			for i := range parts {
				if p := strings.Join(parts[:i+1], "/"); links[p] {
					return fmt.Sprintf("service %s mounts %s, but %s is a symlink in this commit", s.Name, m.Source, p)
				}
			}
		}
	}
	return ""
}

// portsEnv is COPPERFORGE_PORTS: an environment's public ports as
// "port/proto" entries.
func portsEnv(t compose.Template, env string) string {
	var out []string
	for _, p := range t.Published(env) {
		out = append(out, fmt.Sprintf("%d/%s", p.Port, p.Proto))
	}
	return strings.Join(out, ",")
}
