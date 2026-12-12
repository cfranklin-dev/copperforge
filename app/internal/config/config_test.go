package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestNativeDefaults checks issue #77: AGENTFLOW_ALLOW_NATIVE is parsed, and
// a native run listens on loopback with a per-user data directory unless the
// environment says otherwise.
func TestNativeDefaults(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_DISABLED", "true")
	t.Setenv("AGENTFLOW_ADDR", "")
	t.Setenv("AGENTFLOW_DATA_DIR", "")
	t.Setenv("AGENTFLOW_ALLOW_NATIVE", "")
	c, err := Load()
	if err != nil || c.Native {
		t.Fatalf("default: native=%v err=%v", c.Native, err)
	}
	if c.Addr != ":8080" || c.DataDir != "/data" {
		t.Fatalf("container defaults: %q %q", c.Addr, c.DataDir)
	}

	t.Setenv("AGENTFLOW_ALLOW_NATIVE", "true")
	if c, err = Load(); err != nil || !c.Native {
		t.Fatalf("opt-in: native=%v err=%v", c.Native, err)
	}
	home := t.TempDir()
	c.NativeDefaults(home)
	if c.Addr != "127.0.0.1:8080" || c.DataDir != filepath.Join(home, "copperforge") {
		t.Fatalf("native defaults: %q %q", c.Addr, c.DataDir)
	}

	// Explicit settings win.
	t.Setenv("AGENTFLOW_ADDR", "0.0.0.0:9000")
	t.Setenv("AGENTFLOW_DATA_DIR", "/srv/cf")
	c, _ = Load()
	c.NativeDefaults(home)
	if c.Addr != "0.0.0.0:9000" || c.DataDir != "/srv/cf" {
		t.Fatalf("explicit settings: %q %q", c.Addr, c.DataDir)
	}

	t.Setenv("AGENTFLOW_ALLOW_NATIVE", "maybe")
	if _, err := Load(); err == nil {
		t.Fatal("bad boolean accepted")
	}
}

func TestUserDataDir(t *testing.T) {
	d, err := UserDataDir()
	if err != nil || !filepath.IsAbs(d) {
		t.Fatalf("UserDataDir = %q, %v", d, err)
	}
}

// TestRunnerSettings checks issue #97: sandboxes are off without a runner
// URL, a URL needs a long token, and the runner's own configuration has
// stable defaults and validates its limits.
func TestRunnerSettings(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_DISABLED", "true")
	t.Setenv("AGENTFLOW_RUNNER_URL", "")
	t.Setenv("AGENTFLOW_RUNNER_TOKEN", "")
	if c, err := Load(); err != nil || c.RunnerEnabled() {
		t.Fatalf("default: enabled=%v err=%v", c.RunnerEnabled(), err)
	}
	t.Setenv("AGENTFLOW_RUNNER_URL", "http://runner:8090/")
	if _, err := Load(); err == nil {
		t.Fatal("a runner URL without a token was accepted")
	}
	t.Setenv("AGENTFLOW_RUNNER_TOKEN", "0123456789abcdef0123456789abcdef")
	c, err := Load()
	if err != nil || !c.RunnerEnabled() || c.RunnerURL != "http://runner:8090" {
		t.Fatalf("configured: %+v %v", c, err)
	}
	t.Setenv("AGENTFLOW_RUNNER_URL", "runner:8090")
	if _, err := Load(); err == nil {
		t.Fatal("a URL without a scheme was accepted")
	}

	t.Setenv("AGENTFLOW_ADDR", "")
	r, err := LoadRunner()
	if err != nil {
		t.Fatal(err)
	}
	if r.Addr != ":8090" || r.Network != "copperforge-sandbox" || r.MaxSandboxes != 4 || r.CPUs != 2 || r.MemoryMB != 2048 || r.Pids != 512 ||
		r.MaxAge.Minutes() != 120 || r.DockerHost != "unix:///var/run/docker.sock" || r.PublishFrom != 0 || r.PublishAddr != "127.0.0.1" ||
		r.TunnelImage != "" {
		t.Fatalf("runner defaults %+v", r)
	}
	// Publishing dev ports (issue #101).
	t.Setenv("AGENTFLOW_RUNNER_PUBLISH_PORTS", "20000-20019")
	t.Setenv("AGENTFLOW_RUNNER_PUBLISH_ADDR", "0.0.0.0")
	if r, err := LoadRunner(); err != nil || r.PublishFrom != 20000 || r.PublishTo != 20019 || r.PublishAddr != "0.0.0.0" {
		t.Fatalf("publish settings: %+v %v", r, err)
	}
	t.Setenv("AGENTFLOW_RUNNER_PUBLISH_ADDR", "")
	// The cloudflared image for tunnels (issue #109): pinned or off.
	for _, v := range []string{"off", "cloudflare/cloudflared:2026.10.2", "registry.example:5000/cf/cloudflared@sha256:" + strings.Repeat("a", 64)} {
		t.Setenv("AGENTFLOW_RUNNER_TUNNEL_IMAGE", v)
		if r, err := LoadRunner(); err != nil || r.TunnelImage != v {
			t.Errorf("AGENTFLOW_RUNNER_TUNNEL_IMAGE=%s: %+v %v", v, r.TunnelImage, err)
		}
	}
	for _, v := range []string{"cloudflare/cloudflared", "cloudflare/cloudflared:latest", "x y:1"} {
		t.Setenv("AGENTFLOW_RUNNER_TUNNEL_IMAGE", v)
		if _, err := LoadRunner(); err == nil {
			t.Errorf("AGENTFLOW_RUNNER_TUNNEL_IMAGE=%s accepted", v)
		}
	}
	t.Setenv("AGENTFLOW_RUNNER_TUNNEL_IMAGE", "")
	// The Go image for node agent builds (issue #126): pinned only.
	if r, err := LoadRunner(); err != nil || r.BuildImage != "" {
		t.Fatalf("build image default: %q %v", r.BuildImage, err)
	}
	for _, v := range []string{"golang:1.27.4-alpine", "golang:1.27-alpine@sha256:" + strings.Repeat("b", 64)} {
		t.Setenv("AGENTFLOW_RUNNER_BUILD_IMAGE", v)
		if r, err := LoadRunner(); err != nil || r.BuildImage != v {
			t.Errorf("AGENTFLOW_RUNNER_BUILD_IMAGE=%s: %+v %v", v, r.BuildImage, err)
		}
	}
	for _, v := range []string{"golang", "golang:latest", "off"} {
		t.Setenv("AGENTFLOW_RUNNER_BUILD_IMAGE", v)
		if _, err := LoadRunner(); err == nil {
			t.Errorf("AGENTFLOW_RUNNER_BUILD_IMAGE=%s accepted", v)
		}
	}
	t.Setenv("AGENTFLOW_RUNNER_BUILD_IMAGE", "")
	for k, v := range map[string]string{"AGENTFLOW_RUNNER_MAX_SANDBOXES": "0", "AGENTFLOW_RUNNER_CPUS": "lots", "AGENTFLOW_RUNNER_MEMORY_MB": "16",
		"AGENTFLOW_DOCKER_HOST": "/var/run/docker.sock", "AGENTFLOW_RUNNER_TOKEN": "short",
		"AGENTFLOW_RUNNER_PUBLISH_ADDR": "localhost"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := LoadRunner(); err == nil {
				t.Errorf("%s=%s accepted", k, v)
			}
		})
	}
	for _, v := range []string{"80-90", "20000-19000", "x", "20000-30000"} {
		t.Setenv("AGENTFLOW_RUNNER_PUBLISH_PORTS", v)
		if _, err := LoadRunner(); err == nil {
			t.Errorf("AGENTFLOW_RUNNER_PUBLISH_PORTS=%s accepted", v)
		}
	}
}

// TestCloudflareAPI checks issue #142's API base URL override.
func TestCloudflareAPI(t *testing.T) {
	t.Setenv("AGENTFLOW_AUTH_DISABLED", "true")
	t.Setenv("AGENTFLOW_CLOUDFLARE_API_URL", "")
	if c, err := Load(); err != nil || c.CloudflareAPI != "" {
		t.Fatalf("default: %q %v", c.CloudflareAPI, err)
	}
	t.Setenv("AGENTFLOW_CLOUDFLARE_API_URL", "http://127.0.0.1:9000/cf/")
	if c, err := Load(); err != nil || c.CloudflareAPI != "http://127.0.0.1:9000/cf" {
		t.Fatalf("set: %q %v", c.CloudflareAPI, err)
	}
	for _, bad := range []string{"api.cloudflare.com", "ftp://x", "https://user:pw@x"} {
		t.Setenv("AGENTFLOW_CLOUDFLARE_API_URL", bad)
		if _, err := Load(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
