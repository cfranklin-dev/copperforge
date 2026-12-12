// Package config loads Copperforge settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// CookieSecureMode controls the Secure attribute on session cookies.
type CookieSecureMode string

const (
	CookieSecureAuto   CookieSecureMode = "auto"  // Secure when the proxy reports HTTPS
	CookieSecureAlways CookieSecureMode = "true"  // always Secure
	CookieSecureNever  CookieSecureMode = "false" // never Secure (plain-HTTP testing only)
)

// Config holds runtime configuration. All values come from the environment.
type Config struct {
	Addr              string
	DataDir           string
	LogLevel          slog.Level
	AdminPassword     string
	AdminPasswordHash string
	AuthDisabled      bool
	CookieSecure      CookieSecureMode
	SessionTTL        time.Duration
	Workers           int
	BaseURL           string
	AnthropicAPIKey   string
	ShutdownTimeout   time.Duration
	GitAuthorName     string // author of run commits
	GitAuthorEmail    string
	// Native is set by AGENTFLOW_ALLOW_NATIVE (issue #77): the process may
	// serve outside a container, e.g. a release binary run on a desktop.
	Native bool
	// RunnerURL and RunnerToken reach the runner service (issue #97), which
	// builds the coppersmith node agent (issue #126; sandboxes were removed
	// in issue #128). An empty URL leaves it unconfigured. The dev listener
	// settings (AGENTFLOW_DEV_URL, _ADDR, _IDLE_MINUTES) went with the dev
	// server and are ignored.
	RunnerURL   string
	RunnerToken string
	// UpdaterToken authenticates the host updater (issue #129,
	// docker/updater.py) on /updater/*; empty turns the Update Copperforge
	// button off.
	UpdaterToken string
	// CloudflareAPI is the Cloudflare API base URL for node tunnels
	// (issue #142): "" = https://api.cloudflare.com/client/v4. For an API
	// proxy or a test stand-in only.
	CloudflareAPI string
}

// RunnerEnabled reports whether the runner service is configured.
func (c Config) RunnerEnabled() bool { return c.RunnerURL != "" }

// minRunnerToken is the shortest runner token accepted (sandbox.MinTokenLen).
const minRunnerToken = 32

// DBPath is the SQLite database file location.
func (c Config) DBPath() string { return filepath.Join(c.DataDir, "agentflow.db") }

// ReposDir holds one git repository per project.
func (c Config) ReposDir() string { return filepath.Join(c.DataDir, "repos") }

// Load reads the configuration from the environment and validates it.
func Load() (Config, error) {
	c := Config{
		Addr:              env("AGENTFLOW_ADDR", ":8080"),
		DataDir:           env("AGENTFLOW_DATA_DIR", "/data"),
		AdminPassword:     os.Getenv("AGENTFLOW_ADMIN_PASSWORD"),
		AdminPasswordHash: os.Getenv("AGENTFLOW_ADMIN_PASSWORD_HASH"),
		CookieSecure:      CookieSecureMode(strings.ToLower(env("AGENTFLOW_COOKIE_SECURE", "auto"))),
		BaseURL:           strings.TrimRight(os.Getenv("AGENTFLOW_BASE_URL"), "/"),
		AnthropicAPIKey:   strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")),
		ShutdownTimeout:   15 * time.Second,
		GitAuthorName:     env("AGENTFLOW_GIT_AUTHOR_NAME", "Copperforge"),
		GitAuthorEmail:    env("AGENTFLOW_GIT_AUTHOR_EMAIL", "copperforge@localhost"),
		RunnerURL:         strings.TrimRight(os.Getenv("AGENTFLOW_RUNNER_URL"), "/"),
		RunnerToken:       strings.TrimSpace(os.Getenv("AGENTFLOW_RUNNER_TOKEN")),
		UpdaterToken:      strings.TrimSpace(os.Getenv("AGENTFLOW_UPDATER_TOKEN")),
		CloudflareAPI:     strings.TrimRight(strings.TrimSpace(os.Getenv("AGENTFLOW_CLOUDFLARE_API_URL")), "/"),
	}

	var errs []error
	var err error

	if c.Native, err = boolEnv("AGENTFLOW_ALLOW_NATIVE", false); err != nil {
		errs = append(errs, err)
	}
	if c.AuthDisabled, err = boolEnv("AGENTFLOW_AUTH_DISABLED", false); err != nil {
		errs = append(errs, err)
	}
	if c.Workers, err = intEnv("AGENTFLOW_WORKERS", 2); err != nil {
		errs = append(errs, err)
	} else if c.Workers < 1 || c.Workers > 32 {
		errs = append(errs, fmt.Errorf("AGENTFLOW_WORKERS must be between 1 and 32, got %d", c.Workers))
	}
	hours, err := intEnv("AGENTFLOW_SESSION_HOURS", 168)
	if err != nil {
		errs = append(errs, err)
	} else if hours < 1 {
		errs = append(errs, errors.New("AGENTFLOW_SESSION_HOURS must be at least 1"))
	}
	c.SessionTTL = time.Duration(hours) * time.Hour

	switch strings.ToLower(env("AGENTFLOW_LOG_LEVEL", "info")) {
	case "debug":
		c.LogLevel = slog.LevelDebug
	case "info":
		c.LogLevel = slog.LevelInfo
	case "warn", "warning":
		c.LogLevel = slog.LevelWarn
	case "error":
		c.LogLevel = slog.LevelError
	default:
		errs = append(errs, errors.New("AGENTFLOW_LOG_LEVEL must be debug, info, warn or error"))
	}

	switch c.CookieSecure {
	case CookieSecureAuto, CookieSecureAlways, CookieSecureNever:
	default:
		errs = append(errs, errors.New("AGENTFLOW_COOKIE_SECURE must be auto, true or false"))
	}

	if !c.AuthDisabled && c.AdminPassword == "" && c.AdminPasswordHash == "" {
		errs = append(errs, errors.New("set AGENTFLOW_ADMIN_PASSWORD or AGENTFLOW_ADMIN_PASSWORD_HASH (or AGENTFLOW_AUTH_DISABLED=true if the reverse proxy authenticates users)"))
	}
	if strings.ContainsAny(c.GitAuthorName+c.GitAuthorEmail, "<>\n") {
		errs = append(errs, errors.New("AGENTFLOW_GIT_AUTHOR_NAME and AGENTFLOW_GIT_AUTHOR_EMAIL must not contain <, > or newlines"))
	}
	if c.AdminPassword != "" && len(c.AdminPassword) < 12 {
		errs = append(errs, errors.New("AGENTFLOW_ADMIN_PASSWORD must be at least 12 characters"))
	}
	if c.RunnerURL != "" {
		if u, err := url.Parse(c.RunnerURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, errors.New("AGENTFLOW_RUNNER_URL must look like http://runner:8090"))
		}
		if len(c.RunnerToken) < minRunnerToken {
			errs = append(errs, fmt.Errorf("AGENTFLOW_RUNNER_TOKEN must be at least %d characters when AGENTFLOW_RUNNER_URL is set (e.g. openssl rand -hex 32)", minRunnerToken))
		}
	}

	if c.CloudflareAPI != "" {
		if u, err := url.Parse(c.CloudflareAPI); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			errs = append(errs, errors.New("AGENTFLOW_CLOUDFLARE_API_URL must be an http(s) URL such as https://api.cloudflare.com/client/v4"))
		}
	}
	if c.UpdaterToken != "" && len(c.UpdaterToken) < minRunnerToken {
		errs = append(errs, fmt.Errorf("AGENTFLOW_UPDATER_TOKEN must be at least %d characters (e.g. openssl rand -hex 32)", minRunnerToken))
	}
	return c, errors.Join(errs...)
}

// Runner is the sandbox runner's configuration (issue #97): the process
// started with `copperforge runner`, which holds the Docker socket.
type Runner struct {
	Addr         string
	Token        string
	DockerHost   string
	Network      string
	Instance     string
	MaxSandboxes int
	CPUs         float64
	MemoryMB     int64
	Pids         int64
	MaxAge       time.Duration
	LogLevel     slog.Level
	Native       bool
	// Publishing dev server ports on the Docker host (issue #101):
	// PublishFrom..PublishTo, 0 = off; bound to PublishAddr.
	PublishFrom int
	PublishTo   int
	PublishAddr string
	// TunnelImage is the cloudflared image for Cloudflare tunnels (issue
	// #109): "" = the built-in pinned default (sandbox.DefaultTunnelImage),
	// TunnelsOff = tunnels are off, else an image pinned by digest or an
	// exact version tag.
	TunnelImage string
	// BuildImage is the Go image the runner builds the coppersmith node
	// agent in (issue #126): "" = the built-in pinned default
	// (sandbox.DefaultBuildImage), else an image pinned by digest or an
	// exact version tag.
	BuildImage string
}

// TunnelsOff is the AGENTFLOW_RUNNER_TUNNEL_IMAGE value that turns
// Cloudflare tunnels off.
const TunnelsOff = "off"

// pinnedImage is an image reference pinned by a sha256 digest or a tag
// other than latest.
var pinnedImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:-]{0,200}(@sha256:[a-f0-9]{64}|:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})$`)

// LoadRunner reads the runner's configuration from the environment.
func LoadRunner() (Runner, error) {
	r := Runner{
		Addr:       env("AGENTFLOW_ADDR", ":8090"),
		Token:      strings.TrimSpace(os.Getenv("AGENTFLOW_RUNNER_TOKEN")),
		DockerHost: env("AGENTFLOW_DOCKER_HOST", "unix:///var/run/docker.sock"),
		Network:    env("AGENTFLOW_RUNNER_NETWORK", "copperforge-sandbox"),
		Instance:   env("AGENTFLOW_RUNNER_INSTANCE", "copperforge"),
		LogLevel:   slog.LevelInfo,
	}
	var errs []error
	var err error
	if len(r.Token) < minRunnerToken {
		errs = append(errs, fmt.Errorf("AGENTFLOW_RUNNER_TOKEN must be set to at least %d characters (e.g. openssl rand -hex 32), the same value as Copperforge's", minRunnerToken))
	}
	if !strings.HasPrefix(r.DockerHost, "unix://") && !strings.HasPrefix(r.DockerHost, "tcp://") {
		errs = append(errs, errors.New("AGENTFLOW_DOCKER_HOST must start with unix:// or tcp://"))
	}
	if r.Native, err = boolEnv("AGENTFLOW_ALLOW_NATIVE", false); err != nil {
		errs = append(errs, err)
	}
	if r.MaxSandboxes, err = intEnv("AGENTFLOW_RUNNER_MAX_SANDBOXES", 4); err != nil {
		errs = append(errs, err)
	} else if r.MaxSandboxes < 1 || r.MaxSandboxes > 64 {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_MAX_SANDBOXES must be between 1 and 64"))
	}
	if v := env("AGENTFLOW_RUNNER_CPUS", "2"); v != "" {
		if r.CPUs, err = strconv.ParseFloat(v, 64); err != nil || r.CPUs < 0.1 || r.CPUs > 64 {
			errs = append(errs, errors.New("AGENTFLOW_RUNNER_CPUS must be a number between 0.1 and 64"))
		}
	}
	mem, err := intEnv("AGENTFLOW_RUNNER_MEMORY_MB", 2048)
	if err != nil {
		errs = append(errs, err)
	} else if mem < 128 || mem > 1<<20 {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_MEMORY_MB must be at least 128"))
	}
	r.MemoryMB = int64(mem)
	pids, err := intEnv("AGENTFLOW_RUNNER_PIDS", 512)
	if err != nil {
		errs = append(errs, err)
	} else if pids < 32 || pids > 1<<20 {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_PIDS must be at least 32"))
	}
	r.Pids = int64(pids)
	age, err := intEnv("AGENTFLOW_RUNNER_MAX_AGE_MINUTES", 120)
	if err != nil {
		errs = append(errs, err)
	} else if age < 5 {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_MAX_AGE_MINUTES must be at least 5"))
	}
	r.MaxAge = time.Duration(age) * time.Minute
	r.PublishAddr = env("AGENTFLOW_RUNNER_PUBLISH_ADDR", "127.0.0.1")
	if net.ParseIP(r.PublishAddr) == nil {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_PUBLISH_ADDR must be an IP address, e.g. 127.0.0.1 (loopback only) or 0.0.0.0 (every interface)"))
	}
	if v := env("AGENTFLOW_RUNNER_PUBLISH_PORTS", ""); v != "" {
		if r.PublishFrom, r.PublishTo, err = portRange(v); err != nil {
			errs = append(errs, fmt.Errorf("AGENTFLOW_RUNNER_PUBLISH_PORTS: %w", err))
		}
	}
	r.TunnelImage = env("AGENTFLOW_RUNNER_TUNNEL_IMAGE", "")
	if v := r.TunnelImage; v != "" && v != TunnelsOff && (!pinnedImage.MatchString(v) || strings.HasSuffix(v, ":latest")) {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_TUNNEL_IMAGE must be a cloudflared image pinned by digest (cloudflare/cloudflared@sha256:...) or an exact version tag (cloudflare/cloudflared:2026.10.2), or off"))
	}
	r.BuildImage = env("AGENTFLOW_RUNNER_BUILD_IMAGE", "")
	if v := r.BuildImage; v != "" && (!pinnedImage.MatchString(v) || strings.HasSuffix(v, ":latest")) {
		errs = append(errs, errors.New("AGENTFLOW_RUNNER_BUILD_IMAGE must be a Go image pinned by digest (golang:1.27-alpine@sha256:...) or an exact version tag (golang:1.27.4-alpine)"))
	}
	if strings.ToLower(env("AGENTFLOW_LOG_LEVEL", "info")) == "debug" {
		r.LogLevel = slog.LevelDebug
	}
	return r, errors.Join(errs...)
}

// maxPublishPorts bounds the publish port range.
const maxPublishPorts = 1000

// portRange parses "20000-20019" (or a single port) into its bounds, which
// must be unprivileged ports, at most maxPublishPorts apart.
func portRange(v string) (int, int, error) {
	lo, hi, found := strings.Cut(strings.TrimSpace(v), "-")
	if !found {
		hi = lo
	}
	from, err1 := strconv.Atoi(strings.TrimSpace(lo))
	to, err2 := strconv.Atoi(strings.TrimSpace(hi))
	switch {
	case err1 != nil || err2 != nil:
		return 0, 0, errors.New("must be a port range such as 20000-20019")
	case from < 1024 || to > 65535 || from > to:
		return 0, 0, errors.New("ports must be between 1024 and 65535, low to high")
	case to-from+1 > maxPublishPorts:
		return 0, 0, fmt.Errorf("at most %d ports", maxPublishPorts)
	}
	return from, to, nil
}

// NativeDefaults adjusts a configuration for running outside a container
// (issue #77): unless set explicitly, the server listens on loopback only
// (127.0.0.1:8080, like the compose file's published port) and keeps its
// data in a per-user directory instead of /data. home is the user's data
// directory base (see UserDataDir).
func (c *Config) NativeDefaults(home string) {
	if env("AGENTFLOW_ADDR", "") == "" {
		c.Addr = "127.0.0.1:8080"
	}
	if env("AGENTFLOW_DATA_DIR", "") == "" {
		c.DataDir = filepath.Join(home, "copperforge")
	}
}

// UserDataDir is where a native Copperforge keeps its data by default:
// $XDG_DATA_HOME or ~/.local/share on Linux and other Unixes, and the
// platform's per-user application directory on macOS and Windows.
func UserDataDir() (string, error) {
	switch runtime.GOOS {
	case "darwin", "windows", "ios", "plan9":
		return os.UserConfigDir()
	}
	if d := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(d) {
		return d, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share"), nil
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func boolEnv(key string, def bool) (bool, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s must be a boolean, got %q", key, v)
	}
	return b, nil
}

func intEnv(key string, def int) (int, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return def, fmt.Errorf("%s must be an integer, got %q", key, v)
	}
	return n, nil
}
