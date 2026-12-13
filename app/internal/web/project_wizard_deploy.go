package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"copperforge/internal/cloudflare"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/store"
)

// The wizard's Deployment details (issue #147): the containers the
// project runs with on its nodes and optional public hostnames through
// the nodes' Cloudflare tunnels.
//
// Claude's plan recommends a container template (planContainers). The
// administrator picks it or one of the two plain presets; the choice and
// the Confirm box are the approval, and the template is saved when the
// project is created. Only the administrator's dev and prod ports are
// public: applyWizardPorts makes the recommendation's main port public on
// them and every other port private. The ports are applied at render and
// build time, never stored in the plan.

// Container choices of the wizard.
const (
	containersClaude = "claude" // Claude's recommendation
	containersApp    = compose.PresetApp
	containersStatic = compose.PresetStatic
)

// wizardTemplateSchema is the planner's schema for a template: the fields
// of package compose a new project needs, every one required. Structured
// outputs allow at most 24 optional parameters per request, which the
// full proposal schema (templateSchema) far exceeds; host ports, protocol,
// networks, restart and memory are left to the Docker tab (the ports
// come from the administrator anyway).
func wizardTemplateSchema() map[string]any {
	str := map[string]any{"type": "string"}
	integer := map[string]any{"type": "integer"}
	boolean := map[string]any{"type": "boolean"}
	strs := map[string]any{"type": "array", "items": str}
	obj := func(props map[string]any) map[string]any {
		var req []string
		for k := range props {
			req = append(req, k)
		}
		slices.Sort(req)
		return map[string]any{"type": "object", "additionalProperties": false, "required": req, "properties": props}
	}
	list := func(item map[string]any) map[string]any { return map[string]any{"type": "array", "items": item} }
	name := map[string]any{"type": "string", "description": "lowercase letter, then lowercase letters and digits (at most 30)"}
	return obj(map[string]any{
		"postgres": map[string]any{"type": "integer", "description": "managed PostgreSQL major version, 0 = none"},
		"volumes":  list(obj(map[string]any{"name": name})),
		"services": list(obj(map[string]any{
			"name":       name,
			"preset":     map[string]any{"type": "string", "enum": []string{"", compose.PresetApp, compose.PresetStatic}},
			"source":     map[string]any{"type": "string", "enum": []string{compose.SourceBuild, compose.SourceImage}},
			"image":      map[string]any{"type": "string", "description": "for source image, e.g. redis:8-alpine; empty for build"},
			"context":    map[string]any{"type": "string", "description": "for source build: folder of the repository, . = root; empty for image"},
			"dockerfile": map[string]any{"type": "string", "description": "for source build, relative to the context; empty for image"},
			"command":    map[string]any{"type": "array", "items": str, "description": "argv replacing the image's command; empty = the image's own"},
			"ports":      list(obj(map[string]any{"container": integer, "public": boolean, "primary": boolean})),
			"mounts": list(obj(map[string]any{
				"kind":      map[string]any{"type": "string", "enum": []string{compose.MountVolume, compose.MountTmpfs, compose.MountRepo}},
				"source":    map[string]any{"type": "string", "description": "volume name (declared in volumes), repository path for repo, empty for tmpfs"},
				"target":    map[string]any{"type": "string", "description": "absolute path in the container"},
				"read_only": boolean,
			})),
			"env":        list(obj(map[string]any{"key": str, "value": str})),
			"env_file":   map[string]any{"type": "boolean", "description": "read the app directory's .env (secrets an administrator sets on the project's .env tab)"},
			"database":   map[string]any{"type": "boolean", "description": "use the managed database (needs postgres)"},
			"depends_on": strs,
		})),
	})
}

// planMaxContainerSummary bounds the recommendation's summary.
const planMaxContainerSummary = 1000

// planContainers is Claude's container recommendation.
type planContainers struct {
	Summary  string           `json:"summary"`
	Template compose.Template `json:"template"`
}

// parsePlanContainers validates a recommendation: a valid template (unknown
// fields refused) whose main port can be made public, with a PostgreSQL
// version Copperforge offers.
func parsePlanContainers(raw json.RawMessage) (*planContainers, error) {
	var rep struct {
		Summary  string          `json:"summary"`
		Template json.RawMessage `json:"template"`
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		return nil, fmt.Errorf("not the expected JSON: %w", err)
	}
	summary := strings.Join(strings.Fields(rep.Summary), " ")
	if summary == "" || len([]rune(summary)) > planMaxContainerSummary {
		return nil, errors.New("its summary is empty or too long")
	}
	// Decoded strictly but validated only with the ports applied: the
	// reply's host ports do not matter, the administrator's replace them.
	var t compose.Template
	tdec := json.NewDecoder(strings.NewReader(string(rep.Template)))
	tdec.DisallowUnknownFields()
	if err := tdec.Decode(&t); err != nil {
		return nil, fmt.Errorf("the template is not the expected JSON: %w", err)
	}
	// A static site service is the preset's own (its nginx configuration
	// hides dotfiles), whatever the reply put in it.
	for i, sv := range t.Services {
		if sv.Preset != compose.PresetStatic {
			continue
		}
		std, _ := compose.AddPreset(compose.Template{}, compose.PresetStatic, compose.PresetOptions{ProdPort: 80})
		ref := std.Services[0]
		ref.Name, ref.DependsOn, ref.Networks, ref.MemoryMB = sv.Name, sv.DependsOn, sv.Networks, sv.MemoryMB
		t.Services[i] = ref
	}
	t = compose.Normalize(t)
	if t.Postgres != 0 && !deploy.ValidPostgresMajor(t.Postgres) {
		return nil, fmt.Errorf("PostgreSQL %d is not offered", t.Postgres)
	}
	if _, err := applyWizardPorts(t, 8080, 80); err != nil {
		return nil, err
	}
	return &planContainers{Summary: summary, Template: t}, nil
}

// applyWizardPorts returns t with exactly one public port, the main one
// (the port marked primary, else the first public TCP port, else the
// first TCP port), published on prod (and dev, when it differs); every
// other port is private to the project's services.
func applyWizardPorts(t compose.Template, dev, prod int) (compose.Template, error) {
	b, _ := json.Marshal(t) // a deep copy
	var out compose.Template
	_ = json.Unmarshal(b, &out)
	type at struct{ s, p int }
	main := at{-1, -1}
	pick := func(ok func(compose.Port) bool) {
		for si, sv := range out.Services {
			for pi, p := range sv.Ports {
				if main.s < 0 && p.Proto() == "tcp" && ok(p) {
					main = at{si, pi}
				}
			}
		}
	}
	pick(func(p compose.Port) bool { return p.Public && p.Primary })
	pick(func(p compose.Port) bool { return p.Public })
	pick(func(compose.Port) bool { return true })
	if main.s < 0 {
		return out, errors.New("no service listens on a TCP port that could be the app's public port")
	}
	if dev == prod {
		dev = 0
	}
	for si := range out.Services {
		for pi := range out.Services[si].Ports {
			p := &out.Services[si].Ports[pi]
			if si == main.s && pi == main.p {
				p.Public, p.Primary, p.Prod, p.Dev = true, true, prod, dev
			} else {
				p.Public, p.Primary, p.Prod, p.Dev = false, false, 0, 0
			}
		}
	}
	return compose.Clean(out)
}

// wizardTemplate is the template the administrator's choice gives.
func wizardTemplate(w wizardFields, p *projectPlan) (compose.Template, error) {
	switch w.Containers {
	case containersClaude:
		if p == nil || p.Containers == nil {
			return compose.Template{}, errors.New("Claude has not recommended containers: plan with Claude, or pick a preset")
		}
		return applyWizardPorts(p.Containers.Template, w.DevPort, w.ProdPort)
	case containersApp:
		return compose.AddPreset(compose.Template{}, compose.PresetApp, compose.PresetOptions{AppPort: w.AppPort, ProdPort: w.ProdPort, DevPort: w.DevPort})
	case containersStatic:
		return compose.AddPreset(compose.Template{}, compose.PresetStatic, compose.PresetOptions{ProdPort: w.ProdPort, DevPort: w.DevPort})
	}
	return compose.Template{}, errors.New("choose the containers")
}

// serviceLine is one container as the wizard and the specification show it.
type serviceLine struct {
	Name, Runs, Ports, Storage, Notes string
}

// describeTemplate lists a template's services in plain words.
func describeTemplate(t compose.Template) []serviceLine {
	var out []serviceLine
	for _, sv := range t.Services {
		l := serviceLine{Name: sv.Name}
		if sv.Source == compose.SourceBuild {
			ctx := sv.Context
			if ctx == "" || ctx == "." {
				ctx = "the repository root"
			}
			df := sv.Dockerfile
			if df == "" {
				df = "Dockerfile"
			}
			l.Runs = "built from " + df + " in " + ctx
		} else {
			l.Runs = "image " + sv.Image
		}
		if len(sv.Command) > 0 {
			l.Runs += ", command " + strings.Join(sv.Command, " ")
		}
		var ports []string
		for _, p := range sv.Ports {
			s := strconv.Itoa(p.Container) + "/" + p.Proto()
			if p.Public {
				s += " public on " + strconv.Itoa(p.HostPort(compose.ScopeProd)) + " (prod) and " + strconv.Itoa(p.HostPort(compose.ScopeDev)) + " (dev)"
			} else {
				s += " (private)"
			}
			ports = append(ports, s)
		}
		l.Ports = strings.Join(ports, ", ")
		var st []string
		for _, m := range sv.Mounts {
			switch m.Kind {
			case compose.MountVolume:
				st = append(st, "volume "+m.Source+" at "+m.Target)
			case compose.MountTmpfs:
				st = append(st, "tmpfs at "+m.Target)
			case compose.MountRepo:
				st = append(st, "repository "+m.Source+" at "+m.Target+" (read-only)")
			}
		}
		l.Storage = strings.Join(st, ", ")
		var notes []string
		if sv.Database {
			notes = append(notes, "uses the managed database (DATABASE_URL and PG* variables)")
		}
		if sv.EnvFile {
			notes = append(notes, "reads the app's .env (the project's .env tab)")
		}
		var keys []string // values are plain settings, never secrets (compose.EnvVar)
		for _, e := range sv.Env {
			kv := e.Key + "=" + e.Value
			if e.Scope != "" && e.Scope != compose.ScopeAll {
				kv += " (" + e.Scope + ")"
			}
			keys = append(keys, kv)
		}
		if len(keys) > 0 {
			notes = append(notes, "environment "+strings.Join(keys, ", "))
		}
		if sv.MemoryMB > 0 {
			notes = append(notes, fmt.Sprintf("memory limit %d MB", sv.MemoryMB))
		}
		if len(sv.DependsOn) > 0 {
			notes = append(notes, "starts after "+strings.Join(sv.DependsOn, ", "))
		}
		l.Notes = strings.Join(notes, "; ")
		out = append(out, l)
	}
	return out
}

// templateSpecText is the containers part of the build's specification.
func templateSpecText(t compose.Template) string {
	var b strings.Builder
	b.WriteString("- Containers (Copperforge compiles them into docker compose files; the repository must provide what they build from):\n")
	for _, l := range describeTemplate(t) {
		fmt.Fprintf(&b, "  - %s: %s", l.Name, l.Runs)
		for _, x := range []string{l.Ports, l.Storage, l.Notes} {
			if x != "" {
				b.WriteString("; " + x)
			}
		}
		b.WriteString("\n")
	}
	if t.Postgres > 0 {
		fmt.Fprintf(&b, "  - a managed PostgreSQL %d database, reachable as host db by the services that use it\n", t.Postgres)
	}
	return b.String()
}

// wizardHost is an optional public hostname for one environment.
type wizardHost struct {
	Env, Sub, Zone string
	Node           int64
}

// Hostname is the full name ("" when none was entered; the zone itself
// for the apex name "@", issue #151).
func (h wizardHost) Hostname() string {
	if h.Sub == "" {
		return ""
	}
	return joinHost(h.Sub, h.Zone)
}

// wizardTunnelState says whether a picked node can route a hostname.
type wizardTunnelState struct {
	Node  string // the node's name ("" = no node picked)
	State string // "on", "off", or another tunnel state
}

// On reports whether routes can be added on the node's tunnel.
func (t wizardTunnelState) On() bool { return t.State == store.TunnelOn }

// tunnelState reads a node's tunnel state for the form.
func (s *Server) tunnelState(ctx context.Context, nodeID int64) wizardTunnelState {
	if nodeID == 0 {
		return wizardTunnelState{}
	}
	ts := wizardTunnelState{State: tunnelOff}
	if n, err := s.store.GetNode(ctx, nodeID); err == nil {
		ts.Node = n.Name
	}
	if t, err := s.store.GetTunnel(ctx, nodeID); err == nil {
		ts.State = t.State
	}
	return ts
}

// checkWizardHosts validates the hostnames before the project exists: the
// environment has a node whose tunnel is on, the zone is the account's,
// the name is free in Copperforge and Cloudflare holds no record for it
// that Copperforge did not create (EnsureCNAME checks again when the
// route is made). It returns the zones by name.
func (s *Server) checkWizardHosts(ctx context.Context, f formData, hosts []wizardHost) map[string]cloudflare.Zone {
	var want []wizardHost
	for _, h := range hosts {
		if h.Sub != "" { // the domain select always posts a value
			want = append(want, h)
		}
	}
	if len(want) == 0 {
		return nil
	}
	c, err := s.cfClient(ctx)
	if err != nil || c == nil {
		for _, h := range want {
			f.Errors[h.Env+"_host"] = "Set the Cloudflare API token under Settings → Cloudflare first, or leave the hostname empty."
		}
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	zs, zerr := s.zones(cctx, c)
	zones := map[string]cloudflare.Zone{}
	for _, z := range zs {
		zones[z.Name] = z
	}
	seen := map[string]bool{}
	for _, h := range want {
		key := h.Env + "_host"
		switch {
		case h.Sub != apexName && !validSubdomain(h.Sub):
			f.Errors[key] = "Use letters, digits and hyphens, with dots between names (e.g. shop or dev.shop), or @ for the domain itself."
		case zerr != nil:
			f.Errors[key] = "The domains could not be listed: " + zerr.Error()
		case zones[h.Zone].ID == "":
			f.Errors[key] = "Choose one of the domains the API token can edit."
		case h.Node == 0:
			f.Errors[key] = "Pick the " + h.Env + " node, or leave the hostname empty."
		case !s.tunnelState(ctx, h.Node).On():
			f.Errors[key] = "The " + h.Env + " node's tunnel is not on: turn it on on the node's Tunnels tab, or leave the hostname empty."
		case len(h.Hostname()) > 253:
			f.Errors[key] = "The hostname is too long."
		case seen[h.Hostname()]:
			f.Errors[key] = "Use a different hostname for each environment."
		default:
			if taken, err := s.store.RouteHostnameTaken(ctx, h.Hostname(), 0); err != nil || taken {
				f.Errors[key] = h.Hostname() + " is already routed by a tunnel."
				break
			}
			recs, err := c.Records(cctx, zones[h.Zone].ID, h.Hostname())
			if err != nil {
				f.Errors[key] = "The DNS records could not be checked: " + err.Error()
				break
			}
			for _, r := range recs {
				if r.Blocks(h.Hostname() == h.Zone) {
					f.Errors[key] = (&cloudflare.RecordExistsError{Name: h.Hostname(), Type: r.Type}).Error()
				}
			}
		}
		seen[h.Hostname()] = true
	}
	return zones
}

// addWizardRoutes creates the hostnames' tunnel routes for a new project
// (its deployment settings are saved, so the routes point at its app). A
// failure is reported, not fatal: the project and its build go on.
func (s *Server) addWizardRoutes(ctx context.Context, projectID int64, hosts []wizardHost, zones map[string]cloudflare.Zone) []string {
	var problems []string
	c, err := s.cfClient(ctx)
	if err != nil || c == nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	for _, h := range hosts {
		if h.Sub == "" {
			continue
		}
		t, err := s.store.GetTunnel(ctx, h.Node)
		if err != nil || t.State != store.TunnelOn {
			problems = append(problems, h.Hostname()+": the node's tunnel is not on")
			continue
		}
		z := zones[h.Zone]
		rt := store.TunnelRoute{NodeID: h.Node, Hostname: h.Hostname(), ZoneID: z.ID, ZoneName: z.Name, ProjectID: projectID, Env: h.Env, Scheme: "http"}
		recID, err := c.EnsureCNAME(cctx, rt.ZoneID, rt.ZoneName, rt.Hostname, t.TunnelID)
		if err != nil {
			problems = append(problems, h.Hostname()+": "+err.Error())
			continue
		}
		rt.DNSRecordID, rt.DNSState = recID, store.DNSOK
		saved, err := s.store.SaveRoute(ctx, rt)
		if err != nil {
			problems = append(problems, h.Hostname()+": "+err.Error())
			continue
		}
		if err := s.pushIngress(cctx, c, t.TunnelID, h.Node); err != nil {
			problems = append(problems, h.Hostname()+": the tunnel could not be updated: "+err.Error())
		}
		_ = s.store.AddProjectEvent(ctx, projectID, "info", "node.tunnel", fmt.Sprintf("Tunnel route %s added by the new-project wizard (%s)", saved.Hostname, s.routeService(ctx, saved)))
	}
	return problems
}
