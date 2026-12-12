package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Agent builds (issue #126): Copperforge builds the coppersmith node agent
// on demand from the source embedded in its binary. The runner does it in
// a container of its own choosing, with a fixed command, so the endpoint
// cannot be used to run anything else: the caller sends only the source
// tar and the version string (a hex hash).

// KindBuild labels the short-lived container of an agent build.
const KindBuild = "build"

// DefaultBuildImage is the Go toolchain image agent builds run in:
// golang:1.27-alpine (Go 1.27.4) pinned by its multi-arch index digest,
// because it compiles a binary that runs as root on every node. Override
// it with AGENTFLOW_RUNNER_BUILD_IMAGE (pinned too) when upgrading Go.
const DefaultBuildImage = "golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280"

// BuildTimeout bounds the build command (module downloads included).
const BuildTimeout = 10 * time.Minute

// MaxBuildOutput caps the tar of built binaries the runner returns.
const MaxBuildOutput = 256 << 20

var buildVersionRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidBuildVersion reports whether v is an agent version (64 hex digits).
func ValidBuildVersion(v string) bool { return buildVersionRe.MatchString(v) }

// buildScript builds cmd/coppersmith for linux/amd64 and linux/arm64 into
// out/. $1 is the version (validated hex), passed as a parameter, never
// spliced in. Modules are downloaded through the default Go proxy and
// checked against go.sum; GOTOOLCHAIN=local stops toolchain downloads.
const buildScript = `set -e
export CGO_ENABLED=0 GOOS=linux GOTOOLCHAIN=local GOFLAGS=-mod=readonly
mkdir -p out
for arch in amd64 arm64; do
  GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$1" -o "out/coppersmith-linux-$arch" ./cmd/coppersmith
done`

// BuildAgent builds the agent in a fresh container: upload the source,
// run buildScript, read out/ as a tar, remove the container.
func (d *Docker) BuildAgent(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error) {
	if !ValidBuildVersion(version) {
		return nil, errors.New("invalid agent version")
	}
	image := d.opts.BuildImage
	if image == "" {
		image = DefaultBuildImage
	}
	info, err := d.Create(ctx, Spec{Kind: KindBuild, Owner: "coppersmith-build", Image: image})
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), info.ID) }()
	if err := d.Upload(ctx, info.ID, source); err != nil {
		return nil, fmt.Errorf("upload the agent source: %w", err)
	}
	res, err := d.execRaw(ctx, info.ID, []string{"sh", "-c", buildScript, "copperforge", version}, Workspace, BuildTimeout, 64<<10)
	if err != nil {
		return nil, err
	}
	if !res.OK() {
		return nil, fmt.Errorf("the agent build failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Output))
	}
	resp, err := d.request(ctx, http.MethodGet, "/containers/"+info.ID+"/archive", url.Values{"path": {Workspace + "/out"}}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, dockerError(resp)
	}
	// Read it all before the container is removed.
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxBuildOutput+1))
	if err != nil {
		return nil, err
	}
	if len(b) > MaxBuildOutput {
		return nil, errors.New("the agent build output is too large")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// handleBuildAgent builds the agent (POST /v1/builds/coppersmith?version=):
// the body is the source tar, the reply the tar of binaries. A build takes
// a build slot while it runs.
func (s *Server) handleBuildAgent(w http.ResponseWriter, r *http.Request) {
	version := r.URL.Query().Get("version")
	if !ValidBuildVersion(version) {
		writeError(w, http.StatusBadRequest, "invalid", "invalid agent version")
		return
	}
	release, err := s.acquire()
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer release()
	out, err := s.b.BuildAgent(r.Context(), http.MaxBytesReader(w, r.Body, MaxUpload), version)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	defer out.Close()
	s.opts.Log.Info("coppersmith agent built", "version", version[:12])
	w.Header().Set("Content-Type", "application/x-tar")
	_, _ = io.Copy(w, io.LimitReader(out, MaxBuildOutput))
}

// BuildAgent implements Runner.
func (c *Client) BuildAgent(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error) {
	if !ValidBuildVersion(version) {
		return nil, errors.New("invalid agent version")
	}
	target := c.url("builds", "coppersmith") + "?version=" + version
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, source)
	if err != nil {
		return nil, err
	}
	req.Header.Set(TokenHeader, c.token)
	req.Header.Set("Content-Type", "application/x-tar")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sandbox runner: %w", scrub(err))
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp.Body, nil
}
