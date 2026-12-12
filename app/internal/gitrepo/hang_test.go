package gitrepo

import (
	"context"
	"net"
	"testing"
	"time"
)

// silentListener accepts connections and never answers, like a firewalled
// or wedged git server.
func silentListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	return ln.Addr().String()
}

func TestSilentRemoteRespectsDeadline(t *testing.T) {
	addr := silentListener(t)
	priv, _, err := GenerateDeployKey("t")
	if err != nil {
		t.Fatal(err)
	}
	for _, remote := range []Remote{
		{URL: "ssh://git@" + addr + "/x.git", SSHKey: priv},
		{URL: "http://" + addr + "/x.git", Token: "t"},
	} {
		m := New(t.TempDir(), "", "")
		p := Project{ID: 1, Name: "Shop", DefaultBranch: "main", Remote: remote, AllowPush: true}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		start := time.Now()
		done := make(chan error, 1)
		go func() { _, err := m.Save(ctx, p, runCommit(1)); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s: expected an error", remote.URL)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%s: took %s", remote.URL, d)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: Save ignored its deadline", remote.URL)
		}
		cancel()
	}
}
