package sandbox

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeBackend struct {
	list    []Info
	removed []string
	tunnels int
}

func (f *fakeBackend) List(context.Context) ([]Info, error) { return f.list, nil }
func (f *fakeBackend) Remove(_ context.Context, id string) error {
	f.removed = append(f.removed, id)
	return nil
}
func (f *fakeBackend) ReapTunnels(context.Context) (int, error) { return f.tunnels, nil }
func (f *fakeBackend) BuildAgent(_ context.Context, src io.Reader, version string) (io.ReadCloser, error) {
	b, _ := io.ReadAll(src)
	return io.NopCloser(bytes.NewReader(append([]byte("built:"), b...))), nil
}

// TestRunnerAPI covers the runner after issue #128: only the health check
// and the token-protected agent build are served, and leftovers of the
// removed sandboxes (containers and tunnels) are removed at start.
func TestRunnerAPI(t *testing.T) {
	token := strings.Repeat("t", MinTokenLen)
	fb := &fakeBackend{list: []Info{{ID: "aaaaaaaaaaaaaaaa"}, {ID: "bbbbbbbbbbbbbbbb"}}, tunnels: 1}
	srv, err := NewServer(fb, ServerOptions{Token: token})
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.RemoveLeftovers(context.Background()); n != 3 || len(fb.removed) != 2 {
		t.Fatalf("removed %d %v", n, fb.removed)
	}
	hs := httptest.NewServer(srv.Handler())
	defer hs.Close()
	if resp, err := http.Get(hs.URL + "/healthz"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	if resp, _ := http.Post(hs.URL+"/v1/sandboxes", "application/json", strings.NewReader("{}")); resp.StatusCode != http.StatusNotFound &&
		resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("sandbox API still served: %d", resp.StatusCode)
	}
	c, err := NewClient(hs.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	version := strings.Repeat("a", 64)
	out, err := c.BuildAgent(context.Background(), strings.NewReader("src"), version)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(out)
	if string(b) != "built:src" {
		t.Fatalf("build: %q", b)
	}
	bad, _ := NewClient(hs.URL, strings.Repeat("x", MinTokenLen))
	if _, err := bad.BuildAgent(context.Background(), strings.NewReader("src"), version); err == nil {
		t.Fatal("wrong token accepted")
	}
}
