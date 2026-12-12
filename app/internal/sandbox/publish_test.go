package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeEngine answers the Engine API's container list with containers that
// published the given host ports.
func fakeEngine(t *testing.T, instance string, hostPorts ...string) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/json") {
			http.NotFound(w, r)
			return
		}
		var list []map[string]any
		for i, hp := range hostPorts {
			list = append(list, map[string]any{"Id": "c" + string(rune('0'+i)), "Image": "node", "State": "running",
				"Labels": map[string]string{LabelSandbox: instance, labelKind: KindDev, labelHost: hp}})
		}
		// A foreign container's published port does not count.
		list = append(list, map[string]any{"Id": "x", "State": "running", "Labels": map[string]string{LabelSandbox: "other", labelHost: "20002"}})
		_ = json.NewEncoder(w).Encode(list)
	}))
	t.Cleanup(ts.Close)
	return "tcp://" + strings.TrimPrefix(ts.URL, "http://")
}

// TestPublishDevPort checks issue #101 on the runner side: only dev
// sandboxes with a port may ask to be published, the runner picks the
// first free host port of its range (refusing when it has none or all are
// taken), binds it to the configured address, and reports it.
func TestPublishDevPort(t *testing.T) {
	ctx := context.Background()
	base := Spec{Kind: KindDev, Owner: "dev-1-abc", Project: 1, Image: "node:22", Port: 5173, Publish: true}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Spec{
		{Kind: KindRun, Owner: "run-1", Image: "node:22", Port: 5173, Publish: true},
		{Kind: KindDev, Owner: "dev-1", Image: "node:22", Publish: true},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("spec %+v validated", bad)
		}
	}

	host := fakeEngine(t, "cf", "20000", "20001")
	d, err := NewDocker(DockerOptions{Host: host, Network: "sb", Instance: "cf", PublishAddr: "127.0.0.1", PublishFrom: 20000, PublishTo: 20003})
	if err != nil {
		t.Fatal(err)
	}
	p, err := d.freeHostPort(ctx)
	if err != nil || p != 20002 {
		t.Fatalf("free port = %d %v, want 20002", p, err)
	}
	body := d.containerBody(base, map[string]string{labelHost: "20002"}, p)
	raw, _ := json.Marshal(body)
	for _, want := range []string{`"ExposedPorts":{"5173/tcp":{}}`, `"PortBindings":{"5173/tcp":[{"HostIp":"127.0.0.1","HostPort":"20002"}]}`, `"Privileged":false`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("create body lacks %s: %s", want, raw)
		}
	}
	if raw, _ := json.Marshal(d.containerBody(base, map[string]string{}, 0)); strings.Contains(string(raw), "PortBindings") || strings.Contains(string(raw), "ExposedPorts") {
		t.Errorf("unpublished sandbox has port bindings: %s", raw)
	}
	info := d.infoOf("id", "node", map[string]string{labelHost: "20002", labelPort: "5173"}, time.Time{})
	if info.HostAddr != "127.0.0.1" || info.HostPort != 20002 || info.Port != 5173 {
		t.Fatalf("info: %+v", info)
	}

	full, _ := NewDocker(DockerOptions{Host: fakeEngine(t, "cf", "20000", "20001"), Network: "sb", Instance: "cf", PublishAddr: "127.0.0.1", PublishFrom: 20000, PublishTo: 20001})
	if _, err := full.freeHostPort(ctx); !errors.Is(err, ErrPublishDisabled) {
		t.Fatalf("full range: %v", err)
	}
	off, _ := NewDocker(DockerOptions{Host: host, Network: "sb", Instance: "cf"})
	if _, err := off.freeHostPort(ctx); !errors.Is(err, ErrPublishDisabled) {
		t.Fatalf("no range: %v", err)
	}
}
