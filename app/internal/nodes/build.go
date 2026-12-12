// Package nodes is Copperforge's side of the node agents (issue #126): the
// on-demand agent build (Builder) and the WebSocket hub agents connect to
// (Hub). The web package wires both to HTTP routes and the store.
package nodes

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"copperforge/internal/nodeproto"
)

// ErrNoBuilder means no agent binary is built for this Copperforge and
// none can be built because the sandbox runner is not configured.
var ErrNoBuilder = errors.New("the coppersmith agent is built on the sandbox runner, which is not configured: " +
	"start the compose profile \"sandbox\" and set AGENTFLOW_RUNNER_URL and AGENTFLOW_RUNNER_TOKEN (see docs/deployment.md)")

// BuildFunc builds the agent from a source tar for every nodeproto.Arches
// and returns a tar holding out/<nodeproto.BinaryName(arch)> for each.
type BuildFunc func(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error)

// BuildTimeout bounds one agent build.
const BuildTimeout = 15 * time.Minute

// maxBinary caps one built binary.
const maxBinary = 64 << 20

// Builder builds the agent binaries on demand and caches them in Dir,
// keyed by the source version, so they are built once per Copperforge
// version (when the first node is added, or when a connected agent is
// out of date) and then reused.
type Builder struct {
	Dir     string    // cache directory, e.g. /data/coppersmith
	Source  fs.FS     // the embedded agent source (copperforge.AgentSource)
	Build   BuildFunc // nil when there is no sandbox runner
	Log     *slog.Logger
	OnBuilt func() // called after a successful build (offer updates)

	once    sync.Once
	tarball []byte
	version string
	srcErr  error

	mu       sync.Mutex
	building bool
	lastErr  error
}

// BuildStatus is what the UI shows about the agent build.
type BuildStatus struct {
	Version  string
	Built    bool
	Building bool
	Err      string
}

func (b *Builder) source() ([]byte, string, error) {
	b.once.Do(func() {
		b.tarball, b.srcErr = SourceTar(b.Source)
		sum := sha256.Sum256(b.tarball)
		b.version = hex.EncodeToString(sum[:])
	})
	return b.tarball, b.version, b.srcErr
}

// Version is the agent version this Copperforge serves: the SHA-256 of
// its source tar.
func (b *Builder) Version() string {
	_, v, _ := b.source()
	return v
}

func (b *Builder) versionDir() string { return filepath.Join(b.Dir, b.Version()) }

// Binary returns the path and hex SHA-256 of the built binary for an
// architecture; ok is false while none is built.
func (b *Builder) Binary(arch string) (path, sum string, ok bool) {
	if !nodeproto.ValidArch(arch) {
		return "", "", false
	}
	path = filepath.Join(b.versionDir(), nodeproto.BinaryName(arch))
	s, err := os.ReadFile(path + ".sha256")
	if err != nil {
		return "", "", false
	}
	if _, err := os.Stat(path); err != nil {
		return "", "", false
	}
	return path, strings.TrimSpace(string(s)), true
}

// built reports whether every architecture is built.
func (b *Builder) built() bool {
	for _, a := range nodeproto.Arches {
		if _, _, ok := b.Binary(a); !ok {
			return false
		}
	}
	return true
}

// Status reports the build state.
func (b *Builder) Status() BuildStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	st := BuildStatus{Version: b.Version(), Built: b.built(), Building: b.building}
	if b.lastErr != nil && !st.Built {
		st.Err = b.lastErr.Error()
	}
	return st
}

// Ensure starts a build in the background unless the binaries are built
// or a build is running. ctx bounds the build (the server's context). It
// returns ErrNoBuilder at once when nothing is built and nothing can
// build.
func (b *Builder) Ensure(ctx context.Context) error {
	if _, _, err := b.source(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.building || b.built() {
		return nil
	}
	if b.Build == nil {
		b.lastErr = ErrNoBuilder
		return ErrNoBuilder
	}
	b.building, b.lastErr = true, nil
	go func() {
		err := b.run(ctx)
		b.mu.Lock()
		b.building, b.lastErr = false, err
		b.mu.Unlock()
		if err != nil {
			b.Log.Error("coppersmith agent build failed", "err", err)
			return
		}
		b.Log.Info("coppersmith agent built", "version", b.Version())
		if b.OnBuilt != nil {
			b.OnBuilt()
		}
	}()
	return nil
}

func (b *Builder) run(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, BuildTimeout)
	defer cancel()
	src, version, _ := b.source()
	b.Log.Info("building the coppersmith agent", "version", version)
	out, err := b.Build(ctx, bytes.NewReader(src), version)
	if err != nil {
		return err
	}
	defer out.Close()
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(b.Dir, ".build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := extractBinaries(out, tmp); err != nil {
		return err
	}
	dest := b.versionDir()
	_ = os.RemoveAll(dest)
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	// Older versions are no longer served.
	entries, _ := os.ReadDir(b.Dir)
	for _, e := range entries {
		if e.IsDir() && e.Name() != version && !strings.HasPrefix(e.Name(), ".") {
			_ = os.RemoveAll(filepath.Join(b.Dir, e.Name()))
		}
	}
	return nil
}

// extractBinaries reads the build's tar and writes each architecture's
// binary and its .sha256 into dir. Anything else in the tar is ignored.
func extractBinaries(r io.Reader, dir string) error {
	want := map[string]bool{}
	for _, a := range nodeproto.Arches {
		want[nodeproto.BinaryName(a)] = true
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read the build output: %w", err)
		}
		name := filepath.Base(h.Name)
		if h.Typeflag != tar.TypeReg || !want[name] {
			continue
		}
		if h.Size > maxBinary {
			return fmt.Errorf("%s is too large (%d bytes)", name, h.Size)
		}
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		hash := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, hash), io.LimitReader(tr, maxBinary))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		sum := hex.EncodeToString(hash.Sum(nil)) + "\n"
		if err := os.WriteFile(filepath.Join(dir, name+".sha256"), []byte(sum), 0o644); err != nil {
			return err
		}
		delete(want, name)
	}
	if len(want) > 0 {
		var missing []string
		for n := range want {
			missing = append(missing, n)
		}
		return fmt.Errorf("the build produced no %s", strings.Join(missing, ", "))
	}
	return nil
}

// SourceTar packs the agent source into a deterministic tar (sorted
// paths, fixed modes, zero times), leaving out test files, so its hash
// changes only when the agent's code does.
func SourceTar(src fs.FS) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err := fs.WalkDir(src, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, err := fs.ReadFile(src, p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: p, Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg, Format: tar.FormatPAX}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
