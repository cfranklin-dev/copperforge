package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// engineBox is a container of the fake Engine API.
type engineBox struct {
	ID      string
	Image   string
	Labels  map[string]string
	Running bool
	Body    map[string]any // the create request
}

// fakeDocker is a small in-memory Docker Engine API: container create,
// start, inspect, list (with label filters) and delete, image inspect.
type fakeDocker struct {
	mu    sync.Mutex
	boxes map[string]*engineBox
	next  int
	// exitOnStart makes started tunnel containers stop at once with code 1.
	exitOnStart bool
}

func (f *fakeDocker) add(b *engineBox) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boxes[b.ID] = b
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/"+apiVersion)
	parts := strings.Split(strings.Trim(p, "/"), "/")
	notFound := func() {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"No such container"}`)
	}
	switch {
	case r.Method == http.MethodGet && parts[0] == "images":
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodGet && p == "/containers/json":
		var filters map[string][]string
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		var out []map[string]any
	boxes:
		for _, b := range f.boxes {
			for _, l := range filters["label"] {
				k, v, _ := strings.Cut(l, "=")
				if b.Labels[k] != v {
					continue boxes
				}
			}
			state := "exited"
			if b.Running {
				state = "running"
			}
			out = append(out, map[string]any{"Id": b.ID, "Image": b.Image, "State": state, "Labels": b.Labels})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == http.MethodPost && p == "/containers/create":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.next++
		id := fmt.Sprintf("t%063d", f.next)
		labels := map[string]string{}
		for k, v := range body["Labels"].(map[string]any) {
			labels[k] = v.(string)
		}
		f.boxes[id] = &engineBox{ID: id, Image: body["Image"].(string), Labels: labels, Body: body}
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "start":
		b := f.boxes[parts[1]]
		if b == nil {
			notFound()
			return
		}
		b.Running = !f.exitOnStart
		w.WriteHeader(http.StatusNoContent)
	case len(parts) == 3 && parts[0] == "containers" && parts[2] == "json":
		b := f.boxes[parts[1]]
		if b == nil {
			notFound()
			return
		}
		exit := 0
		if !b.Running {
			exit = 1
		}
		// Like Docker, the reply includes the environment; the runner
		// must not pass it on.
		var env any
		if b.Body != nil {
			env = b.Body["Env"]
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Id": b.ID, "Created": "2026-01-01T00:00:00Z",
			"Config": map[string]any{"Image": b.Image, "Labels": b.Labels, "Env": env},
			"State":  map[string]any{"Running": b.Running, "ExitCode": exit, "StartedAt": "2026-01-01T00:00:01Z"}})
	case r.Method == http.MethodDelete && len(parts) == 2 && parts[0] == "containers":
		if f.boxes[parts[1]] == nil {
			notFound()
			return
		}
		delete(f.boxes, parts[1])
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.Method+" "+p, http.StatusTeapot)
	}
}

func tunnelEnv(t *testing.T, image string) (*Docker, *fakeDocker) {
	t.Helper()
	old := tunnelSettle
	tunnelSettle = 0
	t.Cleanup(func() { tunnelSettle = old })
	fd := &fakeDocker{boxes: map[string]*engineBox{}}
	ts := httptest.NewServer(fd)
	t.Cleanup(ts.Close)
	d, err := NewDocker(DockerOptions{Host: "tcp://" + strings.TrimPrefix(ts.URL, "http://"), Network: "sb", Instance: "cf", TunnelImage: image})
	if err != nil {
		t.Fatal(err)
	}
	return d, fd
}

const testTunnelToken = "eyJhIjoiYWNjb3VudCIsInQiOiJ0dW5uZWwiLCJzIjoic2VjcmV0In0=" // pragma: allowlist secret

// TestTunnelSpec checks issue #109 on the runner side against a fake
// Engine API: the runner builds the cloudflared container itself (pinned
// image, fixed command, the dev sandbox's network namespace, no binds,
// capabilities or published ports, read-only, the token only in its
// environment), only next to one of its own running dev sandboxes with a
// port, replaces an old tunnel, never reports the environment, leaves
// tunnels out of List and the sandbox operations, removes them with their
// dev sandbox, and reaps orphans.
func TestTunnelSpec(t *testing.T) {
	ctx := context.Background()
	d, fd := tunnelEnv(t, DefaultTunnelImage)
	devLabels := map[string]string{LabelSandbox: "cf", labelKind: KindDev, labelOwner: "dev-3-abc", labelProject: "3", labelPort: "5173"}
	fd.add(&engineBox{ID: "dev1", Image: "node:22", Labels: devLabels, Running: true})
	fd.add(&engineBox{ID: "run1", Image: "node:22", Labels: map[string]string{LabelSandbox: "cf", labelKind: KindRun, labelPort: "0"}, Running: true})
	fd.add(&engineBox{ID: "foreign", Image: "node:22", Labels: map[string]string{LabelSandbox: "other", labelKind: KindDev, labelPort: "80"}, Running: true})

	if _, err := d.StartTunnel(ctx, "run1", testTunnelToken); err == nil {
		t.Error("a run sandbox got a tunnel")
	}
	if _, err := d.StartTunnel(ctx, "foreign", testTunnelToken); !errors.Is(err, ErrNotFound) {
		t.Errorf("foreign container: %v", err)
	}
	if _, err := d.StartTunnel(ctx, "dev1", "short"); err == nil {
		t.Error("a malformed token was accepted")
	}
	info, err := d.StartTunnel(ctx, "dev1", testTunnelToken)
	if err != nil || !info.Running || info.Image != DefaultTunnelImage {
		t.Fatalf("start: %+v %v", info, err)
	}
	ids, _ := d.tunnelsOf(ctx, "dev1")
	if len(ids) != 1 {
		t.Fatalf("tunnels: %v", ids)
	}
	tunnelID := ids[0]
	raw, _ := json.Marshal(fd.boxes[tunnelID].Body)
	body := string(raw)
	for _, want := range []string{
		`"Image":"` + DefaultTunnelImage + `"`,
		`"Entrypoint":["cloudflared"]`,
		`"Cmd":["--no-autoupdate","tunnel","--metrics","127.0.0.1:20241","run"]`,
		`"Env":["TUNNEL_TOKEN=` + testTunnelToken + `"]`,
		`"NetworkMode":"container:dev1"`,
		`"CapDrop":["ALL"]`, `"Privileged":false`, `"ReadonlyRootfs":true`, `"no-new-privileges"`,
		`"copperforge.sandbox":"cf"`, `"copperforge.kind":"tunnel"`, `"copperforge.parent":"dev1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("create body lacks %s: %s", want, body)
		}
	}
	for _, bad := range []string{"Binds", "Mounts", "CapAdd", "PortBindings", "ExposedPorts", "Devices"} {
		if strings.Contains(body, bad) {
			t.Errorf("create body has %s: %s", bad, body)
		}
	}
	if strings.Count(body, testTunnelToken) != 1 {
		t.Errorf("the token appears outside the environment: %s", body)
	}

	got, err := d.Tunnel(ctx, "dev1")
	if err != nil || !got.Running {
		t.Fatalf("tunnel: %+v %v", got, err)
	}
	if out, _ := json.Marshal(got); strings.Contains(string(out), testTunnelToken) || strings.Contains(string(out), "TUNNEL_TOKEN") {
		t.Errorf("tunnel info leaks the environment: %s", out)
	}
	list, _ := d.List(ctx)
	for _, s := range list {
		if s.ID == tunnelID {
			t.Error("List includes the tunnel")
		}
	}
	if _, err := d.Exec(ctx, tunnelID, ExecRequest{Command: "env"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("exec in the tunnel: %v", err)
	}
	if err := d.Remove(ctx, tunnelID); !errors.Is(err, ErrNotFound) {
		t.Errorf("removing the tunnel as a sandbox: %v", err)
	}
	if _, err := d.StartTunnel(ctx, tunnelID, testTunnelToken); !errors.Is(err, ErrNotFound) {
		t.Errorf("a tunnel beside a tunnel: %v", err)
	}

	// A new tunnel replaces the old one.
	if _, err := d.StartTunnel(ctx, "dev1", testTunnelToken+"x"); err != nil {
		t.Fatal(err)
	}
	if ids, _ := d.tunnelsOf(ctx, "dev1"); len(ids) != 1 || ids[0] == tunnelID {
		t.Errorf("after replace: %v", ids)
	}
	if err := d.StopTunnel(ctx, "dev1"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Tunnel(ctx, "dev1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("after stop: %v", err)
	}

	// A tunnel that exits at once (a refused token) is reported stopped.
	fd.exitOnStart = true
	if info, err := d.StartTunnel(ctx, "dev1", testTunnelToken); err != nil || info.Running || info.ExitCode != 1 {
		t.Errorf("early exit: %+v %v", info, err)
	}
	fd.exitOnStart = false

	// Removing the dev sandbox removes its tunnel.
	if _, err := d.StartTunnel(ctx, "dev1", testTunnelToken); err != nil {
		t.Fatal(err)
	}
	if err := d.Remove(ctx, "dev1"); err != nil {
		t.Fatal(err)
	}
	for id, b := range fd.boxes {
		if b.Labels[labelKind] == kindTunnel {
			t.Errorf("tunnel %s outlived its dev sandbox", id)
		}
	}

	// The reaper removes tunnels whose dev sandbox is gone or stopped.
	fd.add(&engineBox{ID: "orphan", Labels: map[string]string{LabelSandbox: "cf", labelKind: kindTunnel, labelParent: "gone"}, Running: true})
	fd.add(&engineBox{ID: "dev2", Labels: devLabels, Running: false})
	fd.add(&engineBox{ID: "stale", Labels: map[string]string{LabelSandbox: "cf", labelKind: kindTunnel, labelParent: "dev2"}, Running: true})
	fd.add(&engineBox{ID: "dev3", Labels: devLabels, Running: true})
	fd.add(&engineBox{ID: "kept", Labels: map[string]string{LabelSandbox: "cf", labelKind: kindTunnel, labelParent: "dev3"}, Running: true})
	if n, err := d.ReapTunnels(ctx); err != nil || n != 2 {
		t.Errorf("reaped %d %v, want 2", n, err)
	}
	if fd.boxes["kept"] == nil || fd.boxes["orphan"] != nil || fd.boxes["stale"] != nil {
		t.Errorf("after reaping: kept=%v orphan=%v stale=%v", fd.boxes["kept"] != nil, fd.boxes["orphan"] != nil, fd.boxes["stale"] != nil)
	}

	off, _ := tunnelEnv(t, "")
	if _, err := off.StartTunnel(ctx, "dev3", testTunnelToken); !errors.Is(err, ErrTunnelDisabled) {
		t.Errorf("tunnels off: %v", err)
	}
}
