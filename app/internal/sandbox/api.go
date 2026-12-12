// Package sandbox runs project commands in isolated containers (issue #97).
//
// Copperforge never talks to Docker itself. A separate runner process
// (`copperforge runner`, normally its own compose service) holds the Docker
// socket and exposes a narrow, token-protected HTTP API: create a sandbox
// from an image, upload files, run a command, start a background process,
// read its log, proxy HTTP to its port, remove it. The runner builds every
// container specification itself (no bind mounts, no privileged mode, fixed
// limits), so a compromised Copperforge cannot use it to reach the host.
//
// This file holds the types both sides share. client.go is Copperforge's
// side (Client implements Runner), server.go and docker.go are the
// runner's, session.go and tools.go are what workflow steps use.
package sandbox

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Workspace is the directory inside a sandbox that holds the project's
// files; commands run there.
const Workspace = "/workspace"

// Sandbox kinds.
const (
	KindRun = "run" // a workflow step's sandbox; removed when the step ends
	KindDev = "dev" // a project's container dev server
)

// Limits on what the API accepts.
const (
	MaxCommand     = 4096 // bytes in a command line
	MaxArgs        = 16
	MaxArg         = 512
	MaxEnv         = 64
	MaxEnvValue    = 4096
	MaxOutput      = 256 << 10 // bytes of command output a runner keeps (the tail)
	MaxTimeout     = time.Hour
	DefaultTimeout = 10 * time.Minute
	// MaxUpload caps an uploaded archive (the project's files).
	MaxUpload = 256 << 20
)

// Spec describes a sandbox to create. The runner adds everything else (the
// limits, the network, the labels) itself.
type Spec struct {
	Kind    string   `json:"kind"`    // KindRun or KindDev
	Owner   string   `json:"owner"`   // who uses it, e.g. "run-12-step-40" or "dev-3"
	Project int64    `json:"project"` // the project it belongs to
	Image   string   `json:"image"`   // e.g. "node:22-alpine"
	Env     []string `json:"env,omitempty"`
	Port    int      `json:"port,omitempty"` // the port HTTP is proxied to (0 = none)
	// Publish asks the runner to publish Port on the Docker host (issue
	// #101: direct access to a dev server by address and port). Only dev
	// sandboxes with a port may ask, and only a runner with a publish port
	// range configured agrees (ErrPublishDisabled otherwise).
	Publish bool `json:"publish,omitempty"`
}

// Info describes an existing sandbox.
type Info struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Owner   string `json:"owner"`
	Project int64  `json:"project"`
	Image   string `json:"image"`
	Port    int    `json:"port,omitempty"`
	// HostAddr and HostPort are where Port is published on the Docker
	// host (issue #101); HostPort 0 = not published.
	HostAddr string    `json:"host_addr,omitempty"`
	HostPort int       `json:"host_port,omitempty"`
	Created  time.Time `json:"created"`
	// Running is false for a container that stopped (the daemon or host
	// restarted, or its main process died); it can only be removed.
	Running bool `json:"running"`
}

// ExecRequest runs a shell command in a sandbox's workspace. Args are
// passed as positional parameters ($1, $2, ... or "$@"), never spliced into
// the command line, so they reach a command only if it uses them.
type ExecRequest struct {
	Command string        `json:"command"`
	Args    []string      `json:"args,omitempty"`
	Timeout time.Duration `json:"timeout,omitempty"` // 0 = DefaultTimeout
}

// ExecResult is the outcome of a command.
type ExecResult struct {
	ExitCode  int           `json:"exit_code"`
	Output    string        `json:"output"`    // stdout and stderr interleaved; the tail when Truncated
	Truncated bool          `json:"truncated"` // earlier output was dropped
	TimedOut  bool          `json:"timed_out"` // the command was killed at its timeout
	Duration  time.Duration `json:"duration"`
}

// OK reports whether the command finished with exit code 0.
func (r ExecResult) OK() bool { return r.ExitCode == 0 && !r.TimedOut }

// Errors the runner reports.
var (
	// ErrBusy means every sandbox slot is in use; try again later.
	ErrBusy = errors.New("every sandbox slot is in use")
	// ErrNotFound means the sandbox does not exist (any more).
	ErrNotFound = errors.New("sandbox not found")
	// ErrUnavailable means no runner is configured.
	ErrUnavailable = errors.New("sandboxes are not configured (set AGENTFLOW_RUNNER_URL and AGENTFLOW_RUNNER_TOKEN)")
	// ErrTunnelDisabled means the runner has no cloudflared image
	// configured (issue #109).
	ErrTunnelDisabled = errors.New("the runner cannot start Cloudflare tunnels (AGENTFLOW_RUNNER_TUNNEL_IMAGE is set to off)")
	// ErrPublishDisabled means the runner has no publish port range, or
	// every port in it is taken (issue #101).
	ErrPublishDisabled = errors.New("the runner cannot publish dev server ports (set AGENTFLOW_RUNNER_PUBLISH_PORTS on the runner, or free a port in its range)")
)

// TunnelInfo describes a dev sandbox's Cloudflare tunnel container (issue
// #109). It deliberately carries no token, environment or output.
type TunnelInfo struct {
	Running  bool      `json:"running"`
	ExitCode int       `json:"exit_code"` // when it stopped
	Image    string    `json:"image"`
	Started  time.Time `json:"started"`
}

// tunnelToken is the form of a Cloudflare Tunnel token: base64 (of a
// small JSON document), so letters, digits and + / = _ - only.
var tunnelToken = regexp.MustCompile(`^[A-Za-z0-9+/=_-]+$`)

// ValidTunnelToken reports whether s looks like a Cloudflare Tunnel token.
func ValidTunnelToken(s string) bool {
	return len(s) >= 32 && len(s) <= 4096 && tunnelToken.MatchString(s)
}

// ScrubSecret replaces every occurrence of secret in msg, so a token
// never reaches a log line, an error reply or the UI.
func ScrubSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	return strings.ReplaceAll(msg, secret, "[redacted]")
}

var (
	// imageRef is a Docker image reference: an optional registry host
	// (with port), path components, an optional tag and an optional digest.
	imageRef = regexp.MustCompile(`^(?:[a-zA-Z0-9][a-zA-Z0-9.-]*(?::[0-9]{1,5})?/)?[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(?:@sha256:[a-f0-9]{64})?$`)
	ownerRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	// CommandName is the form of a named project command.
	CommandName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	argRe       = regexp.MustCompile(`^[A-Za-z0-9_./:=@,+%^~-]*$`)
)

// ValidImage reports whether s is an acceptable image reference.
func ValidImage(s string) bool { return len(s) <= 255 && imageRef.MatchString(s) }

// Validate checks a spec.
func (s Spec) Validate() error {
	switch s.Kind {
	case KindRun, KindDev:
	default:
		return fmt.Errorf("kind must be %q or %q", KindRun, KindDev)
	}
	if !ownerRe.MatchString(s.Owner) {
		return errors.New("owner must be 1-64 lower-case letters, digits and dashes")
	}
	if s.Project < 0 {
		return errors.New("project must not be negative")
	}
	if !ValidImage(s.Image) {
		return fmt.Errorf("%q is not a valid image reference", s.Image)
	}
	if s.Port < 0 || s.Port > 65535 {
		return errors.New("port must be between 1 and 65535")
	}
	if s.Publish && (s.Kind != KindDev || s.Port == 0) {
		return errors.New("only a dev sandbox with a port can be published")
	}
	if len(s.Env) > MaxEnv {
		return fmt.Errorf("at most %d environment variables", MaxEnv)
	}
	for _, e := range s.Env {
		if err := validEnv(e); err != nil {
			return err
		}
	}
	return nil
}

func validEnv(e string) error {
	name, value, ok := strings.Cut(e, "=")
	if !ok || !envName.MatchString(name) {
		return fmt.Errorf("environment variable %q must look like NAME=value", truncate(e, 40))
	}
	if len(value) > MaxEnvValue || strings.ContainsAny(value, "\x00\n\r") {
		return fmt.Errorf("environment variable %s: the value must be one line of at most %d bytes", name, MaxEnvValue)
	}
	return nil
}

// Validate checks an exec request.
func (r ExecRequest) Validate() error {
	if strings.TrimSpace(r.Command) == "" {
		return errors.New("command is empty")
	}
	if len(r.Command) > MaxCommand || strings.ContainsRune(r.Command, 0) {
		return fmt.Errorf("command must be at most %d bytes without NUL", MaxCommand)
	}
	if err := ValidArgs(r.Args); err != nil {
		return err
	}
	if r.Timeout < 0 || r.Timeout > MaxTimeout {
		return fmt.Errorf("timeout must be at most %s", MaxTimeout)
	}
	return nil
}

// ValidArgs checks command arguments: at most MaxArgs, each at most MaxArg
// bytes of letters, digits and _ . / : = @ , + % ^ ~ -. They are positional
// parameters, so this is a second line of defence, not the first.
func ValidArgs(args []string) error {
	if len(args) > MaxArgs {
		return fmt.Errorf("at most %d arguments", MaxArgs)
	}
	for _, a := range args {
		if len(a) > MaxArg || !argRe.MatchString(a) {
			return fmt.Errorf("argument %q may only contain letters, digits and _ . / : = @ , + %% ^ ~ - (at most %d bytes)", truncate(a, 40), MaxArg)
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
