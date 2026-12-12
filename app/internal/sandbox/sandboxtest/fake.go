// Package sandboxtest provides an in-memory sandbox.Runner for tests.
package sandboxtest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"time"

	"copperforge/internal/sandbox"
)

// Fake is an in-memory sandbox.Runner. Each sandbox keeps the files
// uploaded to it; Respond decides command results (default: exit 0 with
// "ran <command>"), and Handler answers dev server requests.
type Fake struct {
	mu        sync.Mutex
	next      int
	boxes     map[string]*Box
	Created   []sandbox.Spec
	Removed   []string
	Execs     []sandbox.ExecRequest
	Starts    []sandbox.ExecRequest
	Respond   func(box *Box, req sandbox.ExecRequest) (sandbox.ExecResult, error)
	Handler   http.Handler
	BusyTimes int   // Create answers ErrBusy this many times first
	CreateErr error // Create fails with this
	// PublishFrom is the first host port published sandboxes get (issue
	// #101); 0 = publishing is off and Create refuses Publish.
	PublishFrom int
	// Tunnels maps a dev sandbox's ID to the token its tunnel was started
	// with (issue #109); TunnelStarts counts StartTunnel calls.
	Tunnels      map[string]string
	TunnelStarts int
	// TunnelErr makes StartTunnel fail; TunnelExit makes a started tunnel
	// report that it exited with this code (0 = it keeps running).
	TunnelErr  error
	TunnelExit int
	// Builds counts BuildAgent calls (issue #126); BuildFunc replaces the
	// default fake build when set.
	Builds    int
	BuildFunc func(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error)
}

// Box is one fake sandbox.
type Box struct {
	Info  sandbox.Info
	Files map[string]string
	Log   string
}

// Box returns a sandbox by ID (nil when gone).
func (f *Fake) Box(id string) *Box {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.boxes[id]
}

// Live returns the IDs of the existing sandboxes, sorted.
func (f *Fake) Live() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for id := range f.boxes {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// Create implements sandbox.Runner.
func (f *Fake) Create(ctx context.Context, spec sandbox.Spec) (sandbox.Info, error) {
	if err := spec.Validate(); err != nil {
		return sandbox.Info{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.CreateErr != nil {
		return sandbox.Info{}, f.CreateErr
	}
	if f.BusyTimes > 0 {
		f.BusyTimes--
		return sandbox.Info{}, sandbox.ErrBusy
	}
	if f.boxes == nil {
		f.boxes = map[string]*Box{}
	}
	f.next++
	id := fmt.Sprintf("box%d", f.next)
	info := sandbox.Info{ID: id, Kind: spec.Kind, Owner: spec.Owner, Project: spec.Project, Image: spec.Image, Port: spec.Port,
		Created: time.Now().UTC(), Running: true}
	if spec.Publish {
		if f.PublishFrom == 0 {
			return sandbox.Info{}, sandbox.ErrPublishDisabled
		}
		// Like the runner: the first port no live sandbox holds.
		used := map[int]bool{}
		for _, b := range f.boxes {
			used[b.Info.HostPort] = true
		}
		port := f.PublishFrom
		for used[port] {
			port++
		}
		info.HostAddr, info.HostPort = "127.0.0.1", port
	}
	f.boxes[id] = &Box{Info: info, Files: map[string]string{}}
	f.Created = append(f.Created, spec)
	return info, nil
}

func (f *Fake) get(id string) (*Box, error) {
	b := f.boxes[id]
	if b == nil {
		return nil, sandbox.ErrNotFound
	}
	return b, nil
}

// Upload implements sandbox.Runner.
func (f *Fake) Upload(ctx context.Context, id string, archive io.Reader) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.get(id)
	if err != nil {
		return err
	}
	tr := tar.NewReader(archive)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		b.Files[strings.TrimPrefix(h.Name, "./")] = string(data)
	}
}

// DeleteFiles implements sandbox.Runner.
func (f *Fake) DeleteFiles(ctx context.Context, id string, paths []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.get(id)
	if err != nil {
		return err
	}
	for _, p := range paths {
		delete(b.Files, p)
	}
	return nil
}

// Exec implements sandbox.Runner.
func (f *Fake) Exec(ctx context.Context, id string, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	f.mu.Lock()
	b, err := f.get(id)
	f.Execs = append(f.Execs, req)
	respond := f.Respond
	f.mu.Unlock()
	if err != nil {
		return sandbox.ExecResult{}, err
	}
	if respond != nil {
		return respond(b, req)
	}
	return sandbox.ExecResult{Output: "ran " + req.Command + "\n", Duration: time.Second}, nil
}

// Start implements sandbox.Runner.
func (f *Fake) Start(ctx context.Context, id string, req sandbox.ExecRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.get(id)
	if err != nil {
		return err
	}
	f.Starts = append(f.Starts, req)
	b.Log += "started " + req.Command + "\n"
	return nil
}

// Logs implements sandbox.Runner.
func (f *Fake) Logs(ctx context.Context, id string, max int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.get(id)
	if err != nil {
		return "", err
	}
	return b.Log, nil
}

// Remove implements sandbox.Runner.
func (f *Fake) Remove(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.boxes[id]; !ok {
		return nil
	}
	delete(f.boxes, id)
	delete(f.Tunnels, id) // the runner removes a dev sandbox's tunnel with it
	f.Removed = append(f.Removed, id)
	return nil
}

// StartTunnel implements sandbox.Runner: like the runner, only a dev
// sandbox with a port may have a tunnel, and a new one replaces the old.
func (f *Fake) StartTunnel(ctx context.Context, id, token string) (sandbox.TunnelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, err := f.get(id)
	if err != nil {
		return sandbox.TunnelInfo{}, err
	}
	if !sandbox.ValidTunnelToken(token) {
		return sandbox.TunnelInfo{}, fmt.Errorf("sandbox runner: invalid tunnel token")
	}
	if b.Info.Kind != sandbox.KindDev || b.Info.Port == 0 {
		return sandbox.TunnelInfo{}, fmt.Errorf("sandbox runner: only a dev server sandbox can have a tunnel")
	}
	f.TunnelStarts++
	if f.TunnelErr != nil {
		return sandbox.TunnelInfo{}, f.TunnelErr
	}
	if f.Tunnels == nil {
		f.Tunnels = map[string]string{}
	}
	f.Tunnels[id] = token
	return f.tunnelInfo(), nil
}

func (f *Fake) tunnelInfo() sandbox.TunnelInfo {
	return sandbox.TunnelInfo{Running: f.TunnelExit == 0, ExitCode: f.TunnelExit, Image: "cloudflare/cloudflared:test", Started: time.Now().UTC()}
}

// Tunnel implements sandbox.Runner.
func (f *Fake) Tunnel(ctx context.Context, id string) (sandbox.TunnelInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.get(id); err != nil {
		return sandbox.TunnelInfo{}, err
	}
	if _, ok := f.Tunnels[id]; !ok {
		return sandbox.TunnelInfo{}, sandbox.ErrNotFound
	}
	return f.tunnelInfo(), nil
}

// StopTunnel implements sandbox.Runner.
func (f *Fake) StopTunnel(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.Tunnels, id)
	return nil
}

// TunnelToken returns the token of a sandbox's tunnel and whether it has one.
func (f *Fake) TunnelToken(id string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.Tunnels[id]
	return t, ok
}

// List implements sandbox.Runner.
func (f *Fake) List(ctx context.Context) ([]sandbox.Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sandbox.Info
	for _, b := range f.boxes {
		out = append(out, b.Info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Stop marks a sandbox's container stopped, as after a daemon restart.
func (f *Fake) Stop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.boxes[id]; b != nil {
		b.Info.Running = false
	}
}

// Transport implements sandbox.Runner: requests go to Handler; a missing
// sandbox gets the runner's not_found reply.
func (f *Fake) Transport(id string) http.RoundTripper {
	return rt{f: f, id: id}
}

type rt struct {
	f  *Fake
	id string
}

func (t rt) RoundTrip(r *http.Request) (*http.Response, error) {
	t.f.mu.Lock()
	_, err := t.f.get(t.id)
	h := t.f.Handler
	t.f.mu.Unlock()
	if err != nil {
		rec := httptest.NewRecorder()
		rec.Header().Set(sandbox.ErrorHeader, "not_found")
		rec.Header().Set("Content-Type", "application/json")
		rec.WriteHeader(http.StatusNotFound)
		_, _ = rec.WriteString(`{"error":"sandbox not found","code":"not_found"}`)
		return rec.Result(), nil
	}
	if h == nil {
		h = http.NotFoundHandler()
	}
	if r.Body == nil {
		r.Body = http.NoBody // as a server would
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// BuildAgent implements sandbox.Runner (issue #126): BuildFunc answers when
// set; otherwise it returns a tar with a small fake binary per architecture
// whose content names the arch and version. Builds counts the calls.
func (f *Fake) BuildAgent(ctx context.Context, source io.Reader, version string) (io.ReadCloser, error) {
	f.mu.Lock()
	f.Builds++
	fn := f.BuildFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, source, version)
	}
	if _, err := io.Copy(io.Discard, source); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, arch := range []string{"amd64", "arm64"} {
		body := []byte("coppersmith-" + arch + "-" + version)
		_ = tw.WriteHeader(&tar.Header{Name: "out/coppersmith-linux-" + arch, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(body)
	}
	_ = tw.Close()
	return io.NopCloser(&buf), nil
}
