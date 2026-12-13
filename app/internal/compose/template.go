// Package compose holds a project's container template (issue #143): the
// services, storage, networks and exposed ports its app runs with on the
// nodes, entered as structured fields on the project's Docker tab (or
// proposed by a run and accepted by an administrator), validated here and
// compiled into docker compose files that Copperforge commits to the
// project's repository (.copperforge/compose*.yaml).
//
// The template cannot express anything that would reach past the
// coppersmith user's rootless Docker or the app's own directory: no
// privileged mode, capabilities, devices, host networking or namespaces,
// no bind mount except read-only paths of the repository inside the app
// directory, no Docker socket, and every published port is declared. The
// compiler escapes every value the template carries, so compose
// interpolation never sees a variable that Copperforge did not write.
//
// The package imports nothing of Copperforge, so the store can validate
// templates and the deploy package can compile them.
package compose

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Source kinds of a service.
const (
	SourceBuild = "build" // built from the repository (a Dockerfile)
	SourceImage = "image" // a published image
)

// Mount kinds.
const (
	MountVolume = "volume" // a named volume of the template, kept across deployments
	MountTmpfs  = "tmpfs"  // memory only, emptied when the container restarts
	MountRepo   = "repo"   // a path of the repository (the app directory), read-only
)

// Environment scopes of a variable.
const (
	ScopeAll  = "all"
	ScopeDev  = "dev"
	ScopeProd = "prod"
)

// Restart policies.
var restarts = []string{"unless-stopped", "always", "on-failure", "no"}

// Limits of a template.
const (
	MaxServices  = 20
	MaxPorts     = 20 // per service
	MaxMounts    = 20 // per service
	MaxEnv       = 100
	MaxVolumes   = 20
	MaxNetworks  = 10
	MaxArgs      = 64
	MaxArg       = 2000
	MaxEnvValue  = 4096
	MaxMemoryMB  = 1 << 20
	MinMemoryMB  = 16
	MaxSummary   = 2000
	maxPathLen   = 255
	maxImageLen  = 255
	maxNameLen   = 30
	maxTargetLen = 255
)

// DBNetwork is the template's name of the managed database's network
// (issue #127): services with Database join it.
const DBNetwork = "cfdb"

// DBEnvNames are the variables a service with Database gets from the
// managed database; they override the same names in the app's .env, so a
// template may not set them on such a service.
var DBEnvNames = []string{"DATABASE_URL", "PGHOST", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSSLMODE"}

// Template is a project's container template.
type Template struct {
	Services []Service `json:"services"`
	Volumes  []Volume  `json:"volumes,omitempty"`
	Networks []Network `json:"networks,omitempty"`
	// Postgres is the managed PostgreSQL major version (issue #127, now a
	// preset); 0 = no managed database. The database is not a compose
	// service: the fixed deploy script runs it, so the password is made
	// on the node and its guarantees (backups, no version change) hold.
	Postgres int `json:"postgres,omitempty"`
}

// Service is one container of the app.
type Service struct {
	Name       string   `json:"name"`
	Preset     string   `json:"preset,omitempty"` // the preset it started from ("" = custom)
	Source     string   `json:"source"`           // SourceBuild or SourceImage
	Image      string   `json:"image,omitempty"`
	Context    string   `json:"context,omitempty"`    // build context in the repository ("." = root)
	Dockerfile string   `json:"dockerfile,omitempty"` // relative to the context
	Command    []string `json:"command,omitempty"`    // replaces the image's command (argv)
	Restart    string   `json:"restart,omitempty"`
	Ports      []Port   `json:"ports,omitempty"`
	Mounts     []Mount  `json:"mounts,omitempty"`
	Networks   []string `json:"networks,omitempty"` // none = the project's default network
	Env        []EnvVar `json:"env,omitempty"`
	EnvFile    bool     `json:"env_file,omitempty"` // the app directory's .env (the .env tab, issue #183)
	Database   bool     `json:"database,omitempty"` // joins the managed database with its variables
	DependsOn  []string `json:"depends_on,omitempty"`
	MemoryMB   int      `json:"memory_mb,omitempty"` // 0 = no limit
}

// Port is a port a service listens on. A public port is published on the
// node at its environment's host port (Dev 0 = Prod's) and opened in the
// node's firewall; others are reachable only by the project's services.
type Port struct {
	Container int    `json:"container"`
	Protocol  string `json:"protocol,omitempty"` // tcp (default) or udp
	Public    bool   `json:"public,omitempty"`
	Prod      int    `json:"prod,omitempty"`
	Dev       int    `json:"dev,omitempty"`
	// Primary marks the app's main public port: the one tunnels and the
	// Deploy tab use (exactly one when any TCP port is public).
	Primary bool `json:"primary,omitempty"`
}

// HostPort is the port's host port in an environment.
func (p Port) HostPort(env string) int {
	if env == ScopeDev && p.Dev > 0 {
		return p.Dev
	}
	return p.Prod
}

// Proto is the port's protocol ("tcp" when unset).
func (p Port) Proto() string {
	if p.Protocol == "" {
		return "tcp"
	}
	return p.Protocol
}

// Mount puts a volume, a tmpfs or a repository path into a service.
type Mount struct {
	Kind     string `json:"kind"`
	Source   string `json:"source,omitempty"` // volume name, or repository path ("." = the app directory)
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

// Volume is a named volume. Copperforge never deletes one.
type Volume struct {
	Name string `json:"name"`
	// Legacy keeps the name the single-container type gave its /data
	// volume (copperforge-<dir>-data), so a migrated app keeps its data.
	Legacy bool `json:"legacy,omitempty"`
}

// Network is a project-private network.
type Network struct {
	Name     string `json:"name"`
	Internal bool   `json:"internal,omitempty"` // no traffic to or from outside the network
}

// EnvVar is a plain (non-secret) environment variable; secrets belong in
// the app directory's .env on the node.
type EnvVar struct {
	Scope string `json:"scope,omitempty"` // all (default), dev or prod
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Problem is one validation error; Field names the form field it concerns
// ("service.app.ports" and so on, "" = the template).
type Problem struct {
	Field string
	Msg   string
}

// Error lists a template's problems.
type Error struct{ Problems []Problem }

func (e *Error) Error() string {
	var msgs []string
	for _, p := range e.Problems {
		msgs = append(msgs, p.Msg)
	}
	return strings.Join(msgs, " ")
}

// ErrInvalid is wrapped by every validation error (errors.Is).
var ErrInvalid = errors.New("invalid container template")

// Is lets errors.Is(err, ErrInvalid) match.
func (e *Error) Is(target error) bool { return target == ErrInvalid }

var (
	nameRe   = regexp.MustCompile(`^[a-z][a-z0-9]{0,29}$`)
	imageRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[a-f0-9]{64})?$`)
	envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	targetRe = regexp.MustCompile(`^/[A-Za-z0-9._@+/-]*$`)
	pathRe   = regexp.MustCompile(`^[A-Za-z0-9._@+/-]+$`)
)

// ValidName reports whether n can name a service, volume or network.
func ValidName(n string) bool { return nameRe.MatchString(n) }

// cleanRepoPath checks a repository path: relative, inside the repository,
// plain characters, no "..". "." (or "") is the root.
func cleanRepoPath(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" || p == "." || p == "./" {
		return ".", true
	}
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimSuffix(p, "/")
	if len(p) > maxPathLen || !pathRe.MatchString(p) || strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return p, true
}

// Normalize fills defaults (source, restart, protocol, scope, context,
// Dockerfile, the primary port) and cleans paths; Validate reports what it
// cannot fix. The compiler expects a normalized, valid template.
func Normalize(t Template) Template {
	t.Services = append([]Service(nil), t.Services...)
	primary := false
	for i := range t.Services {
		s := &t.Services[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Image = strings.TrimSpace(s.Image)
		if s.Source == "" {
			s.Source = SourceImage
			if s.Image == "" {
				s.Source = SourceBuild
			}
		}
		if s.Restart == "" {
			s.Restart = restarts[0]
		}
		if s.Source == SourceBuild {
			s.Image = ""
			if c, ok := cleanRepoPath(s.Context); ok {
				s.Context = c
			}
			if strings.TrimSpace(s.Dockerfile) == "" {
				s.Dockerfile = "Dockerfile"
			}
			if d, ok := cleanRepoPath(s.Dockerfile); ok && d != "." {
				s.Dockerfile = d
			}
		} else {
			s.Context, s.Dockerfile = "", ""
		}
		s.Ports = append([]Port(nil), s.Ports...)
		for j := range s.Ports {
			p := &s.Ports[j]
			p.Protocol = p.Proto()
			if !p.Public {
				p.Prod, p.Dev, p.Primary = 0, 0, false
			}
			if p.Dev == p.Prod {
				p.Dev = 0
			}
			if p.Primary {
				if primary || p.Protocol != "tcp" {
					p.Primary = false
				}
				primary = primary || p.Primary
			}
		}
		s.Mounts = append([]Mount(nil), s.Mounts...)
		for j := range s.Mounts {
			m := &s.Mounts[j]
			m.Target = strings.TrimSpace(m.Target)
			m.Source = strings.TrimSpace(m.Source)
			switch m.Kind {
			case MountRepo:
				m.ReadOnly = true
				if c, ok := cleanRepoPath(m.Source); ok {
					m.Source = c
				}
			case MountTmpfs:
				m.Source, m.ReadOnly = "", false
			}
		}
		s.Env = append([]EnvVar(nil), s.Env...)
		for j := range s.Env {
			if s.Env[j].Scope == "" {
				s.Env[j].Scope = ScopeAll
			}
			s.Env[j].Key = strings.TrimSpace(s.Env[j].Key)
		}
	}
	if !primary {
	first:
		for i := range t.Services {
			for j, p := range t.Services[i].Ports {
				if p.Public && p.Protocol == "tcp" {
					t.Services[i].Ports[j].Primary = true
					break first
				}
			}
		}
	}
	return t
}

// Validate checks a normalized template.
func Validate(t Template) error {
	var probs []Problem
	add := func(field, format string, args ...any) {
		probs = append(probs, Problem{field, fmt.Sprintf(format, args...)})
	}
	if len(t.Services) == 0 {
		add("services", "Add at least one service.")
	}
	if len(t.Services) > MaxServices {
		add("services", "At most %d services.", MaxServices)
	}
	if len(t.Volumes) > MaxVolumes {
		add("volumes", "At most %d volumes.", MaxVolumes)
	}
	if len(t.Networks) > MaxNetworks {
		add("networks", "At most %d networks.", MaxNetworks)
	}
	if t.Postgres < 0 || t.Postgres > 999 {
		add("postgres", "Choose a PostgreSQL version from the list.")
	}
	volumes := map[string]bool{}
	for _, v := range t.Volumes {
		switch {
		case !ValidName(v.Name):
			add("volumes", "Volume name %q: use a lowercase letter, then lowercase letters and digits (at most %d).", clip(v.Name), maxNameLen)
		case volumes[v.Name]:
			add("volumes", "Volume %s is listed twice.", v.Name)
		case v.Legacy && v.Name != "data":
			add("volumes", "Only the volume data can keep the single-container type's name.")
		}
		volumes[v.Name] = true
	}
	networks := map[string]bool{}
	for _, n := range t.Networks {
		switch {
		case !ValidName(n.Name):
			add("networks", "Network name %q: use a lowercase letter, then lowercase letters and digits (at most %d).", clip(n.Name), maxNameLen)
		case n.Name == "default" || n.Name == DBNetwork:
			add("networks", "The network name %s is reserved.", n.Name)
		case networks[n.Name]:
			add("networks", "Network %s is listed twice.", n.Name)
		}
		networks[n.Name] = true
	}
	services := map[string]bool{}
	for _, s := range t.Services {
		if services[s.Name] {
			add("services", "Service %s is listed twice.", s.Name)
		}
		services[s.Name] = true
	}
	type hostKey struct {
		env, proto string
		port       int
	}
	hosts := map[hostKey]string{}
	envCount := 0
	for _, s := range t.Services {
		f := "service." + s.Name
		if !ValidName(s.Name) {
			add(f+".name", "Service name %q: use a lowercase letter, then lowercase letters and digits (at most %d).", clip(s.Name), maxNameLen)
		}
		switch s.Source {
		case SourceBuild:
			if _, ok := cleanRepoPath(s.Context); !ok {
				add(f+".context", "Service %s: the build context must be a folder of the repository (\".\" for its root), without \"..\".", s.Name)
			}
			if d, ok := cleanRepoPath(s.Dockerfile); !ok || d == "." {
				add(f+".dockerfile", "Service %s: the Dockerfile must be a file of the repository, relative to the build context.", s.Name)
			}
		case SourceImage:
			if len(s.Image) > maxImageLen || !imageRe.MatchString(s.Image) || strings.Contains(s.Image, "..") {
				add(f+".image", "Service %s: give an image such as nginx:1.28-alpine or ghcr.io/owner/app:1.2 (lowercase name, optional tag or @sha256 digest).", s.Name)
			}
		default:
			add(f+".source", "Service %s: build it from the repository or use an image.", s.Name)
		}
		if !contains(restarts, s.Restart) {
			add(f+".restart", "Service %s: choose a restart policy.", s.Name)
		}
		if len(s.Command) > MaxArgs {
			add(f+".command", "Service %s: at most %d command arguments.", s.Name, MaxArgs)
		}
		for _, a := range s.Command {
			if len(a) > MaxArg || strings.ContainsRune(a, 0) {
				add(f+".command", "Service %s: a command argument is too long (at most %d characters) or holds a NUL.", s.Name, MaxArg)
				break
			}
		}
		if s.MemoryMB != 0 && (s.MemoryMB < MinMemoryMB || s.MemoryMB > MaxMemoryMB) {
			add(f+".memory", "Service %s: a memory limit is %d to %d MiB (0 = none).", s.Name, MinMemoryMB, MaxMemoryMB)
		}
		if len(s.Ports) > MaxPorts {
			add(f+".ports", "Service %s: at most %d ports.", s.Name, MaxPorts)
		}
		containerPorts := map[string]bool{}
		for _, p := range s.Ports {
			key := strconv.Itoa(p.Container) + "/" + p.Proto()
			switch {
			case p.Container < 1 || p.Container > 65535:
				add(f+".ports", "Service %s: a container port is 1 to 65535.", s.Name)
				continue
			case p.Proto() != "tcp" && p.Proto() != "udp":
				add(f+".ports", "Service %s: a port's protocol is tcp or udp.", s.Name)
				continue
			case containerPorts[key]:
				add(f+".ports", "Service %s: port %s is listed twice.", s.Name, key)
				continue
			}
			containerPorts[key] = true
			if !p.Public {
				continue
			}
			if p.Prod < 1 || p.Prod > 65535 || p.Dev < 0 || p.Dev > 65535 {
				add(f+".ports", "Service %s: public port %s needs a host port of 1 to 65535 (the dev port is optional).", s.Name, key)
				continue
			}
			for _, env := range []string{ScopeProd, ScopeDev} {
				k := hostKey{env, p.Proto(), p.HostPort(env)}
				if other, ok := hosts[k]; ok {
					add(f+".ports", "Host port %d/%s (%s) is published twice (services %s and %s).", k.port, k.proto, env, other, s.Name)
				}
				hosts[k] = s.Name
			}
		}
		if len(s.Mounts) > MaxMounts {
			add(f+".mounts", "Service %s: at most %d mounts.", s.Name, MaxMounts)
		}
		targets := map[string]bool{}
		for _, m := range s.Mounts {
			if len(m.Target) > maxTargetLen || !targetRe.MatchString(m.Target) || m.Target == "/" || hasDotDot(m.Target) {
				add(f+".mounts", "Service %s: a mount's target must be an absolute path in the container (not /), without \"..\".", s.Name)
				continue
			}
			if targets[m.Target] {
				add(f+".mounts", "Service %s: two mounts at %s.", s.Name, m.Target)
			}
			targets[m.Target] = true
			switch m.Kind {
			case MountVolume:
				if !volumes[m.Source] {
					add(f+".mounts", "Service %s: volume %q is not declared under Storage.", s.Name, clip(m.Source))
				}
			case MountTmpfs:
			case MountRepo:
				if _, ok := cleanRepoPath(m.Source); !ok {
					add(f+".mounts", "Service %s: a repository mount's source must be a path of the repository (\".\" for its root), without \"..\".", s.Name)
				}
			default:
				add(f+".mounts", "Service %s: a mount is a volume, a tmpfs or a read-only repository path.", s.Name)
			}
		}
		for _, n := range s.Networks {
			if !networks[n] {
				add(f+".networks", "Service %s: network %q is not declared under Networks.", s.Name, clip(n))
			}
		}
		// Docker cannot publish a port of a container that is only on
		// internal networks.
		if len(s.Networks) > 0 && hasPublic(s) {
			open := false
			for _, n := range s.Networks {
				for _, d := range t.Networks {
					if d.Name == n && !d.Internal {
						open = true
					}
				}
			}
			if !open {
				add(f+".networks", "Service %s has public ports, which an internal network cannot publish: add a network that is not internal (or none, for the project's default network).", s.Name)
			}
		}
		if s.Database && t.Postgres == 0 {
			add(f+".database", "Service %s uses the managed database, which is off: add the PostgreSQL preset.", s.Name)
		}
		for _, d := range s.DependsOn {
			if d == s.Name || !services[d] {
				add(f+".depends_on", "Service %s: depends on %q, which is not another service.", s.Name, clip(d))
			}
		}
		envCount += len(s.Env)
		seen := map[string]bool{}
		for _, e := range s.Env {
			switch {
			case !envKeyRe.MatchString(e.Key):
				add(f+".env", "Service %s: variable name %q: letters, digits and _, not starting with a digit.", s.Name, clip(e.Key))
			case strings.HasPrefix(strings.ToUpper(e.Key), ReservedEnvPrefix):
				add(f+".env", "Service %s: %s: names starting with %s are set by Copperforge (%s, %s, %s).", s.Name, e.Key, ReservedEnvPrefix, EnvNameVar, PublicURLVar, HostnamesVar)
			case e.Scope != ScopeAll && e.Scope != ScopeDev && e.Scope != ScopeProd:
				add(f+".env", "Service %s: variable %s applies to all, dev or prod.", s.Name, e.Key)
			case len(e.Value) > MaxEnvValue || strings.ContainsRune(e.Value, 0):
				add(f+".env", "Service %s: the value of %s is too long (at most %d characters) or holds a NUL.", s.Name, e.Key, MaxEnvValue)
			case seen[e.Scope+"/"+e.Key]:
				add(f+".env", "Service %s: variable %s is set twice for %s.", s.Name, e.Key, e.Scope)
			case s.Database && contains(DBEnvNames, e.Key):
				add(f+".env", "Service %s: %s comes from the managed database and cannot be set here.", s.Name, e.Key)
			}
			seen[e.Scope+"/"+e.Key] = true
		}
	}
	if envCount > MaxEnv {
		add("env", "At most %d environment variables in all.", MaxEnv)
	}
	if len(probs) > 0 {
		return &Error{Problems: probs}
	}
	return nil
}

// Problems returns a validation error's problems (nil for other errors).
func Problems(err error) []Problem {
	var e *Error
	if errors.As(err, &e) {
		return e.Problems
	}
	return nil
}

// Clean normalizes and validates a template.
func Clean(t Template) (Template, error) {
	t = Normalize(t)
	return t, Validate(t)
}

// Parse reads a template from JSON (a stored one or a proposal), refusing
// unknown fields, then normalizes and validates it.
func Parse(data []byte) (Template, error) {
	var t Template
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return t, &Error{Problems: []Problem{{"", "The template is not valid JSON of the expected shape: " + clip(err.Error()) + "."}}}
	}
	return Clean(t)
}

// JSON encodes a template.
func (t Template) JSON() string {
	b, _ := json.Marshal(t)
	return string(b)
}

// Service returns the named service.
func (t Template) Service(name string) (Service, bool) {
	for _, s := range t.Services {
		if s.Name == name {
			return s, true
		}
	}
	return Service{}, false
}

// Primary returns the primary public port and its service.
func (t Template) Primary() (Service, Port, bool) {
	for _, s := range t.Services {
		for _, p := range s.Ports {
			if p.Primary && p.Public {
				return s, p, true
			}
		}
	}
	return Service{}, Port{}, false
}

// PublicPorts lists the template's public host ports of an environment
// (TCP and UDP alike), sorted and without duplicates.
func (t Template) PublicPorts(env string) []int {
	seen := map[int]bool{}
	var out []int
	for _, s := range t.Services {
		for _, p := range s.Ports {
			if hp := p.HostPort(env); p.Public && !seen[hp] {
				seen[hp] = true
				out = append(out, hp)
			}
		}
	}
	sort.Ints(out)
	return out
}

// Published is a public port of an environment on the node.
type Published struct {
	Port    int
	Proto   string
	Service string
	Primary bool
}

// Published lists the public ports of an environment, the primary first.
func (t Template) Published(env string) []Published {
	var out []Published
	for _, s := range t.Services {
		for _, p := range s.Ports {
			if !p.Public {
				continue
			}
			e := Published{Port: p.HostPort(env), Proto: p.Proto(), Service: s.Name, Primary: p.Primary}
			if p.Primary {
				out = append([]Published{e}, out...)
			} else {
				out = append(out, e)
			}
		}
	}
	return out
}

// UsesDatabase reports whether a service joins the managed database.
func (t Template) UsesDatabase() bool {
	for _, s := range t.Services {
		if s.Database {
			return true
		}
	}
	return false
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

func hasDotDot(p string) bool {
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func clip(s string) string {
	if len(s) > 60 {
		return s[:60] + "…"
	}
	return s
}

// hasPublic reports whether a service publishes a port.
func hasPublic(s Service) bool {
	for _, p := range s.Ports {
		if p.Public {
			return true
		}
	}
	return false
}
