//go:build dockertest

// Integration test against a real Docker daemon. It is opt-in:
//
//	CGO_ENABLED=0 go test -tags dockertest ./internal/sandbox -run Docker -v
//
// It needs the image alpine:3.22 (pulled if missing) and creates only
// containers labelled with a throwaway instance name, which it removes.
package sandbox

import (
	"context"
	"strings"
	"testing"
)

// TestDockerRemovesLeftovers checks issue #128: the runner removes the
// sandboxes earlier versions left behind, and only its own.
func TestDockerRemovesLeftovers(t *testing.T) {
	ctx := context.Background()
	d, err := NewDocker(DockerOptions{Network: "bridge", Instance: "copperforge-test-" + randomHex(4), CPUs: 1, MemoryMB: 128, Pids: 64})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Ping(ctx); err != nil {
		t.Skip("docker unavailable: ", err)
	}
	other, _ := NewDocker(DockerOptions{Network: "bridge", Instance: "copperforge-test-" + randomHex(4), CPUs: 1, MemoryMB: 128, Pids: 64})
	mine, err := d.Create(ctx, Spec{Kind: KindDev, Owner: "dev-1", Project: 1, Image: "alpine:3.22"})
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := other.Create(ctx, Spec{Kind: KindRun, Owner: "run-1-step-1", Project: 1, Image: "alpine:3.22"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Remove(context.Background(), theirs.ID); _ = d.Remove(context.Background(), mine.ID) })
	srv, err := NewServer(d, ServerOptions{Token: strings.Repeat("t", 40)})
	if err != nil {
		t.Fatal(err)
	}
	if n := srv.RemoveLeftovers(ctx); n != 1 {
		t.Fatalf("removed %d", n)
	}
	if list, _ := d.List(ctx); len(list) != 0 {
		t.Fatalf("left %+v", list)
	}
	if list, _ := other.List(ctx); len(list) != 1 {
		t.Fatalf("another instance's container was touched: %+v", list)
	}
}
