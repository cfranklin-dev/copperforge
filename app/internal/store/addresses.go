package store

import (
	"context"
	"net"
	"strconv"
)

// A project's addresses (issues #163, #169): for prod and for dev, the
// Cloudflare tunnel hostnames routed to the app and its LAN address, the
// node's address (the one it enrolled from) with the environment's public
// port. The LAN address is left out when a tunnel-only route closed that
// port on a node with its firewall on. The project header, the deployment
// page, the <deployment> note and the variables each deployment hands its
// containers all come from here, so they cannot drift.

// AppURL is one address of an environment.
type AppURL struct {
	URL, Label string // Label: the hostname, or address:port
	Tunnel     bool   // through a Cloudflare tunnel; else the LAN address
}

// EnvURLs is an environment's addresses, tunnel hostnames first.
type EnvURLs struct {
	Env     string // EnvProd or EnvDev
	URLs    []AppURL
	Stopped bool // turned off, or dev parked while it matches prod (issue #162)
	Off     bool // an administrator turned it off (issue #194)
}

// ProjectAddresses returns the addresses of the project's prod and dev
// apps, prod first; environments without any are left out. Problems
// leave addresses out rather than failing.
func (s *Store) ProjectAddresses(ctx context.Context, projectID int64) []EnvURLs {
	cfg, err := s.GetDeployConfig(ctx, projectID)
	if err != nil || cfg.Target != TargetNode {
		return nil
	}
	routes, _ := s.ProjectRoutes(ctx, projectID)
	var out []EnvURLs
	for _, env := range []string{EnvProd, EnvDev} {
		nodeID := cfg.NodeFor(env)
		if nodeID == 0 {
			continue
		}
		e := EnvURLs{Env: env, Stopped: cfg.Stopped(env), Off: cfg.Off(env)}
		tunnelOnly := false
		for _, r := range routes {
			if r.Env != env || r.NodeID != nodeID || !r.App() {
				continue
			}
			tunnelOnly = tunnelOnly || r.TunnelOnly
			e.URLs = append(e.URLs, AppURL{URL: "https://" + r.Hostname, Label: r.Hostname, Tunnel: true})
		}
		n, err := s.GetNode(ctx, nodeID)
		port := cfg.PortFor(env)
		if ip := net.ParseIP(n.EnrollIP); err == nil && ip != nil && port > 0 && port <= 65535 && !(tunnelOnly && n.Firewall) {
			host := net.JoinHostPort(ip.String(), strconv.Itoa(port))
			e.URLs = append(e.URLs, AppURL{URL: "http://" + host, Label: host})
		}
		if len(e.URLs) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// EnvAddresses returns one environment's addresses (nil when it has none).
func (s *Store) EnvAddresses(ctx context.Context, projectID int64, env string) []AppURL {
	for _, e := range s.ProjectAddresses(ctx, projectID) {
		if e.Env == env {
			return e.URLs
		}
	}
	return nil
}
