package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/cloudflare"
	"copperforge/internal/deploy"
	"copperforge/internal/store"
)

// Cloudflare Tunnels (issue #142): one tunnel per node, run by cloudflared
// as a systemd user service of coppersmith (deploy.TunnelInstallExec, an
// app exec: never root), with hostname -> service routes that Copperforge
// pushes to Cloudflare (ingress and DNS) with the global API token from
// Settings. The tunnel's connector token is read from the API at install
// time and never stored. Copperforge only changes DNS records it created
// (cloudflare.RecordComment).
//
// A route publishes a deployed project app (it follows the app: its port
// comes from the deployment settings at every push, and it moves with the
// app to another node) or a localhost port. "Tunnel only" closes the
// app's public port in the node's firewall at once (nodeSetupConfig leaves
// it out) and moves the environment's health check URL to the hostname.

// Tunnel states shown on a node's Tunnels tab.
const (
	tunnelNoAPI      = "noapi"      // no Cloudflare API token in Settings
	tunnelOff        = "off"        // tunnels are off for this node
	tunnelInstalling = "installing" // being turned on (create tunnel, install cloudflared)
	tunnelRemoving   = "removing"   // being turned off
	tunnelFailed     = "failed"     // the last install or removal failed
	tunnelHealthy    = "healthy"    // cloudflared is connected to Cloudflare
	tunnelDown       = "down"       // on, but cloudflared has no connections
	tunnelUnknown    = "unknown"    // on, but Cloudflare could not be asked
)

// cloudflareTimeout bounds the Cloudflare calls a page or form makes.
const cloudflareTimeout = 20 * time.Second

// tunnelTabView is a node's Tunnels tab.
type tunnelTabView struct {
	State      string
	TunnelName string
	TunnelID   string
	Version    string // cloudflared version on the node
	Pinned     string // the version this Copperforge installs
	Conns      []tunnelConn
	Since      time.Time // when the state last changed
	Error      string    // why the tunnel failed or cannot be checked
	Plan       []string
	Routes     []tunnelRoute
	Form       tunnelRouteForm
	FormOpen   bool
}

// On reports whether the tunnel is working or should be (routes can be
// managed).
func (t tunnelTabView) On() bool {
	return t.State == tunnelHealthy || t.State == tunnelDown || t.State == tunnelUnknown
}

// tunnelConn is one cloudflared connection to Cloudflare's edge.
type tunnelConn struct {
	Colo     string
	OpenedAt time.Time
}

// tunnelRoute is one hostname -> service mapping, as shown.
type tunnelRoute struct {
	store.TunnelRoute
	Service string // what cloudflared forwards to, e.g. http://localhost:8080
}

// tunnelRouteForm is the add/edit route form.
type tunnelRouteForm struct {
	Form    formData
	Edit    int64  // the route being edited (0 = a new one)
	Service string // the chosen service: "app:<project>:<env>" or "local"
	Apps    []tunnelAppOption
	Zones   []string
	ZoneErr string
}

// tunnelAppOption is an app the route form can point at.
type tunnelAppOption struct {
	Value, Label string
}

// cloudflareSettingsView is the Cloudflare card on the Settings page.
type cloudflareSettingsView struct {
	AccountID string
	TokenSet  bool
	Tunnels   int // nodes with a tunnel
}

// HostsFor lists the hostnames routed to a project's app in an environment.
func (t tunnelTabView) HostsFor(projectID int64, env string) []string {
	var out []string
	for _, r := range t.Routes {
		if r.ProjectID == projectID && r.Env == env {
			out = append(out, r.Hostname)
		}
	}
	return out
}

// tunnelName is the name of a node's tunnel in Cloudflare.
func tunnelName(n store.Node) string {
	return "copperforge-" + n.Name + "-" + strconv.FormatInt(n.ID, 10)
}

// cfClient returns the Cloudflare client of the saved settings (nil when
// they are not complete).
func (s *Server) cfClient(ctx context.Context) (*cloudflare.Client, error) {
	c, err := s.store.Cloudflare(ctx)
	if err != nil || !c.Enabled() {
		return nil, err
	}
	return &cloudflare.Client{BaseURL: s.cfBase, AccountID: c.AccountID, Token: c.Token}, nil
}

// cfZones caches the account's zones for the route form.
type cfZones struct {
	mu    sync.Mutex
	key   string
	at    time.Time
	zones []cloudflare.Zone
}

const zonesTTL = 5 * time.Minute

func (s *Server) zones(ctx context.Context, c *cloudflare.Client) ([]cloudflare.Zone, error) {
	key := c.AccountID + "\x00" + c.Token
	s.cfZones.mu.Lock()
	if s.cfZones.key == key && time.Since(s.cfZones.at) < zonesTTL {
		z := s.cfZones.zones
		s.cfZones.mu.Unlock()
		return z, nil
	}
	s.cfZones.mu.Unlock()
	zs, err := c.Zones(ctx)
	if err != nil {
		return nil, err
	}
	s.cfZones.mu.Lock()
	s.cfZones.key, s.cfZones.at, s.cfZones.zones = key, time.Now(), zs
	s.cfZones.mu.Unlock()
	return zs, nil
}

// routeService is what cloudflared forwards a route to ("" when an app's
// deployment settings give it no port).
func (s *Server) routeService(ctx context.Context, r store.TunnelRoute) string {
	if !r.App() {
		return r.Scheme + "://localhost:" + strconv.Itoa(r.Port)
	}
	cfg, err := s.store.GetDeployConfig(ctx, r.ProjectID)
	if err != nil {
		return ""
	}
	p := cfg.PortFor(r.Env)
	if p < 1 || p > 65535 {
		return ""
	}
	return "http://localhost:" + strconv.Itoa(p)
}

// tunnelTab builds a node's Tunnels tab (and its routes for the Info tab:
// live=false asks Cloudflare nothing).
func (s *Server) tunnelTab(r *http.Request, n store.Node, apps []store.NodeApp, live bool) tunnelTabView {
	ctx := r.Context()
	v := tunnelTabView{Pinned: deploy.CloudflaredVersion, TunnelName: tunnelName(n)}
	routes, _ := s.store.NodeRoutes(ctx, n.ID)
	for _, rt := range routes {
		v.Routes = append(v.Routes, tunnelRoute{TunnelRoute: rt, Service: s.routeService(ctx, rt)})
	}
	if !live {
		return v
	}
	v.Plan = []string{
		"Create the tunnel " + v.TunnelName + " in your Cloudflare account",
		"Keep coppersmith's systemd user session running without a login (lingering)",
		"Install cloudflared " + deploy.CloudflaredVersion + " (checked against its pinned SHA-256) in ~/.local/bin for coppersmith",
		"Run it as the coppersmith user service " + deploy.TunnelService + "; it only connects out to Cloudflare, so no port is opened",
	}
	t, err := s.store.GetTunnel(ctx, n.ID)
	c, cerr := s.cfClient(ctx)
	switch {
	case errors.Is(err, store.ErrNotFound) && c == nil:
		v.State = tunnelNoAPI
		if cerr != nil {
			v.Error = cerr.Error()
		}
		return v
	case errors.Is(err, store.ErrNotFound):
		v.State = tunnelOff
		return v
	case err != nil:
		v.State, v.Error = tunnelUnknown, err.Error()
		return v
	}
	v.TunnelName, v.TunnelID, v.Version, v.Since, v.Error = t.Name, t.TunnelID, t.Version, t.UpdatedAt, t.Error
	switch t.State {
	case store.TunnelInstalling:
		v.State = tunnelInstalling
		return v
	case store.TunnelRemoving:
		v.State = tunnelRemoving
		return v
	case store.TunnelFailed:
		v.State = tunnelFailed
		return v
	}
	if c == nil {
		v.State, v.Error = tunnelUnknown, "The Cloudflare API token was removed in Settings: the tunnel keeps running, but its state and routes can't be checked or changed."
		return v
	}
	cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	tun, err := c.GetTunnel(cctx, t.TunnelID)
	switch {
	case err != nil:
		v.State, v.Error = tunnelUnknown, "Cloudflare could not be asked about the tunnel: "+err.Error()
	case tun.Healthy():
		v.State = tunnelHealthy
	default:
		v.State = tunnelDown
		v.Error = "cloudflared has no connection to Cloudflare. Is the node offline, or is outbound port 7844 blocked?"
	}
	for _, cn := range tun.Connections {
		v.Conns = append(v.Conns, tunnelConn{Colo: cn.Colo, OpenedAt: cn.OpenedAt})
		if cn.ClientVersion != "" {
			v.Version = cn.ClientVersion
		}
	}
	v.Form = s.routeForm(cctx, c, apps, formData{Values: url.Values{}, Errors: formErrors{}})
	return v
}

// routeForm fills the route form's choices around a form's values.
func (s *Server) routeForm(ctx context.Context, c *cloudflare.Client, apps []store.NodeApp, f formData) tunnelRouteForm {
	tf := tunnelRouteForm{Form: f}
	for _, a := range apps {
		tf.Apps = append(tf.Apps, tunnelAppOption{Value: fmt.Sprintf("app:%d:%s", a.ProjectID, a.Env),
			Label: fmt.Sprintf("%s (%s) · port %d", a.ProjectName, a.Env, a.StaticPort)})
	}
	tf.Service = f.Get("service")
	if tf.Service == "" && len(tf.Apps) > 0 {
		tf.Service = tf.Apps[0].Value
	}
	if tf.Service == "" {
		tf.Service = "local"
	}
	if c != nil {
		zs, err := s.zones(ctx, c)
		if err != nil {
			tf.ZoneErr = "The zones could not be listed: " + err.Error()
		}
		for _, z := range zs {
			tf.Zones = append(tf.Zones, z.Name)
		}
	}
	return tf
}

// handleTunnelOn turns a node's tunnel on (or retries a failed one).
func (s *Server) handleTunnelOn(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	back := "/nodes/" + itoa64(n.ID) + "/tunnels"
	c, err := s.cfClient(r.Context())
	switch {
	case err != nil:
		s.serverError(w, r, err)
		return
	case c == nil:
		s.setFlash(w, r, "error", "Add a Cloudflare API token under Settings first.")
		s.redirect(w, r, back)
		return
	case n.Status != store.NodeActive:
		s.setFlash(w, r, "error", "The node must be approved first.")
		s.redirect(w, r, back)
		return
	}
	if _, connected, _ := s.deployer.Nodes.Node(r.Context(), n.ID); !connected {
		s.setFlash(w, r, "error", "The node's agent is not connected.")
		s.redirect(w, r, back)
		return
	}
	if _, err := s.store.StartTunnel(r.Context(), n.ID, tunnelName(n)); err != nil {
		if errors.Is(err, store.ErrConflict) {
			s.setFlash(w, r, "error", "The tunnel is already being changed.")
			s.redirect(w, r, back)
			return
		}
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.tunnel", "Cloudflare tunnel of node "+n.Name+" turned on")
	go s.installTunnel(n.ID)
	s.redirect(w, r, back)
}

// installTunnel creates the node's tunnel in Cloudflare (once), pushes its
// routes, makes sure coppersmith's user session lingers, and installs and
// starts cloudflared on the node. Its outcome goes to the tunnel's row.
func (s *Server) installTunnel(nodeID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.chatCtx), 20*time.Minute)
	defer cancel()
	version, err := s.doInstallTunnel(ctx, nodeID)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	// The job's deadline may have passed: the outcome is written anyway, or
	// the tunnel would stay "installing" until a restart.
	wctx := context.WithoutCancel(ctx)
	if ferr := s.store.FinishTunnel(wctx, nodeID, version, msg); ferr != nil {
		s.log.Warn("finish tunnel", "node", nodeID, "err", ferr)
	}
	if err != nil {
		_ = s.store.AddEvent(wctx, 0, "warn", "node.tunnel", fmt.Sprintf("Cloudflare tunnel of node #%d could not be set up: %s", nodeID, msg))
		s.tunnelFirewall(nodeID) // a failed tunnel closes no port
		return
	}
	if err := s.applyTunnel(ctx, nodeID); err != nil {
		s.log.Warn("apply tunnel routes", "node", nodeID, "err", err)
	}
	// Tunnel-only apps' ports close only now that the tunnel works.
	s.tunnelFirewall(nodeID)
}

func (s *Server) doInstallTunnel(ctx context.Context, nodeID int64) (string, error) {
	c, err := s.cfClient(ctx)
	if err != nil {
		return "", err
	}
	if c == nil {
		return "", errors.New("the Cloudflare API token is not set (Settings)")
	}
	n, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return "", err
	}
	t, err := s.store.GetTunnel(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if t.TunnelID == "" {
		tun, err := c.CreateTunnel(ctx, t.Name)
		if err != nil {
			return "", fmt.Errorf("create the tunnel %s: %w", t.Name, err)
		}
		if err := s.store.SetTunnelID(ctx, nodeID, tun.ID); err != nil {
			return "", err
		}
		t.TunnelID = tun.ID
	}
	if err := s.pushIngress(ctx, c, t.TunnelID, nodeID); err != nil {
		return "", err
	}
	// The firewall request also turns lingering on (SetupConfig.Tunnel):
	// the user service needs coppersmith's session running.
	var fw bytes.Buffer
	if err := s.deployer.Nodes.Firewall(ctx, nodeID, &fw); err != nil {
		return "", fmt.Errorf("prepare the node: %w", err)
	}
	tok, err := c.TunnelToken(ctx, t.TunnelID)
	if err != nil {
		return "", fmt.Errorf("read the tunnel's token: %w", err)
	}
	req, err := deploy.TunnelInstallExec("tunnel-"+itoa64(nodeID)+"-"+randomToken(6), n.Arch, tok)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	done, err := s.deployer.Nodes.Exec(ctx, nodeID, req, &out)
	if err != nil {
		return "", fmt.Errorf("install cloudflared: %w", err)
	}
	if done.Exit != 0 || done.Error != "" {
		return "", fmt.Errorf("install cloudflared failed: %s", lastLines(done.Output+"\n"+done.Error, 4))
	}
	v := deploy.InstalledVersion(done.Output)
	if v == "" {
		v = deploy.CloudflaredVersion
	}
	return v, nil
}

// pushIngress sends the node's routes to its tunnel's configuration.
func (s *Server) pushIngress(ctx context.Context, c *cloudflare.Client, tunnelID string, nodeID int64) error {
	routes, err := s.store.NodeRoutes(ctx, nodeID)
	if err != nil {
		return err
	}
	var rules []cloudflare.Ingress
	for _, r := range routes {
		svc := s.routeService(ctx, r)
		if svc == "" || s.routeStopped(ctx, r) != "" { // a parked or turned off app is left out
			continue
		}
		rules = append(rules, cloudflare.Ingress{Hostname: r.Hostname, Service: svc, NoVerify: r.NoVerify})
	}
	if err := c.PutIngress(ctx, tunnelID, rules); err != nil {
		return fmt.Errorf("update the tunnel's routes: %w", err)
	}
	return nil
}

// applyTunnel brings Cloudflare in line with a node's routes: the ingress
// rules and every route's DNS record when the tunnel is on; when it is
// not, the routes' records are removed (they wait for the tunnel).
func (s *Server) applyTunnel(ctx context.Context, nodeID int64) error {
	c, err := s.cfClient(ctx)
	if err != nil || c == nil {
		return err
	}
	routes, err := s.store.NodeRoutes(ctx, nodeID)
	if err != nil {
		return err
	}
	t, terr := s.store.GetTunnel(ctx, nodeID)
	if terr != nil || t.State != store.TunnelOn || t.TunnelID == "" {
		for _, r := range routes {
			if r.DNSRecordID != "" {
				if err := c.DeleteRecord(ctx, r.ZoneID, r.DNSRecordID); err != nil {
					s.log.Warn("delete tunnel route record", "route", r.ID, "err", err)
					continue
				}
			}
			_ = s.store.SetRouteDNS(ctx, r.ID, "", store.DNSPending, "waiting for the node's tunnel")
		}
		return nil
	}
	if err := s.pushIngress(ctx, c, t.TunnelID, nodeID); err != nil {
		return err
	}
	var errs []error
	for _, r := range routes {
		if note := s.routeStopped(ctx, r); note != "" {
			if r.DNSRecordID != "" {
				if err := c.DeleteRecord(ctx, r.ZoneID, r.DNSRecordID); err != nil {
					_ = s.store.SetRouteDNS(ctx, r.ID, r.DNSRecordID, store.DNSError, err.Error())
					errs = append(errs, err)
					continue
				}
			}
			_ = s.store.SetRouteDNS(ctx, r.ID, "", store.DNSPending, note)
			continue
		}
		id, err := c.EnsureCNAME(ctx, r.ZoneID, r.ZoneName, r.Hostname, t.TunnelID)
		if err != nil {
			_ = s.store.SetRouteDNS(ctx, r.ID, r.DNSRecordID, store.DNSError, err.Error())
			errs = append(errs, err)
			continue
		}
		_ = s.store.SetRouteDNS(ctx, r.ID, id, store.DNSOK, "")
	}
	return errors.Join(errs...)
}

// tunnelFirewall re-applies a node's firewall in the background, so a
// tunnel-only change opens or closes app ports now.
func (s *Server) tunnelFirewall(nodeID int64) {
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.chatCtx), 20*time.Minute)
		defer cancel()
		if _, connected, _ := s.deployer.Nodes.Node(ctx, nodeID); !connected {
			return // the next setup or deployment applies it
		}
		if err := s.deployer.Nodes.Firewall(ctx, nodeID, io.Discard); err != nil {
			_ = s.store.AddEvent(ctx, 0, "warn", "node.tunnel", fmt.Sprintf("Firewall of node #%d could not be updated for its tunnel routes: %v", nodeID, err))
		}
	}()
}

// handleTunnelOff turns a node's tunnel off: cloudflared is removed from
// the node, and the tunnel and its routes' DNS records from Cloudflare.
func (s *Server) handleTunnelOff(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	back := "/nodes/" + itoa64(n.ID) + "/tunnels"
	if _, err := s.store.RemovingTunnel(r.Context(), n.ID); err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			s.redirect(w, r, back)
		case errors.Is(err, store.ErrConflict):
			s.setFlash(w, r, "error", "The tunnel is already being changed.")
			s.redirect(w, r, back)
		default:
			s.serverError(w, r, err)
		}
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.tunnel", "Cloudflare tunnel of node "+n.Name+" turned off")
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.chatCtx), 10*time.Minute)
		defer cancel()
		if err := s.removeTunnel(ctx, n.ID, false); err != nil {
			wctx := context.WithoutCancel(ctx)
			_ = s.store.FailTunnel(wctx, n.ID, "turning the tunnel off failed: "+err.Error())
			_ = s.store.AddEvent(wctx, 0, "warn", "node.tunnel", "Cloudflare tunnel of node "+n.Name+" could not be removed: "+err.Error())
			s.tunnelFirewall(n.ID)
			return
		}
		s.tunnelFirewall(n.ID)
	}()
	s.redirect(w, r, back)
}

// removeTunnel stops cloudflared on the node (when connected), deletes the
// routes' DNS records and the tunnel in Cloudflare, puts tunnel-only
// health URLs back and deletes the tunnel's rows. force goes on past
// Cloudflare errors (the node is being deleted).
func (s *Server) removeTunnel(ctx context.Context, nodeID int64, force bool) error {
	t, err := s.store.GetTunnel(ctx, nodeID)
	if err != nil {
		return err
	}
	if _, connected, _ := s.deployer.Nodes.Node(ctx, nodeID); connected {
		done, err := s.deployer.Nodes.Exec(ctx, nodeID, deploy.TunnelRemoveExec("tunnel-"+itoa64(nodeID)+"-"+randomToken(6)), io.Discard)
		if (err != nil || done.Exit != 0) && !force {
			return fmt.Errorf("remove cloudflared from the node: %s", firstErr(err, lastLines(done.Output+"\n"+done.Error, 3)))
		}
	}
	routes, err := s.store.NodeRoutes(ctx, nodeID)
	if err != nil {
		return err
	}
	c, err := s.cfClient(ctx)
	if err != nil {
		return err
	}
	if c == nil && !force {
		return errors.New("the Cloudflare API token is not set (Settings), so the tunnel can't be deleted in Cloudflare")
	}
	if c != nil {
		for _, r := range routes {
			if err := c.DeleteRecord(ctx, r.ZoneID, r.DNSRecordID); err != nil && !force {
				return fmt.Errorf("delete the DNS record of %s: %w", r.Hostname, err)
			}
		}
		if t.TunnelID != "" {
			if err := c.DeleteTunnel(ctx, t.TunnelID); err != nil && !force {
				return fmt.Errorf("delete the tunnel: %w", err)
			}
		}
	}
	for _, r := range routes {
		s.restoreHealth(ctx, r)
	}
	return s.store.DeleteTunnel(ctx, nodeID)
}

func firstErr(err error, msg string) string {
	if err != nil {
		return err.Error()
	}
	return msg
}

var labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// apexName is the name that stands for the domain itself in a hostname
// field (issue #151); the route form also takes an empty name for it.
const apexName = "@"

// joinHost is the hostname of a name in a zone; the apex name is the
// zone itself.
func joinHost(sub, zone string) string {
	if sub == "" || sub == apexName {
		return zone
	}
	return sub + "." + zone
}

// validSubdomain checks the name part of a hostname ("shop", "dev.shop").
func validSubdomain(s string) bool {
	if s == "" || len(s) > 200 {
		return false
	}
	for _, l := range strings.Split(s, ".") {
		if !labelRe.MatchString(l) {
			return false
		}
	}
	return true
}

// routeFromForm reads the route form into r. Values are checked against
// the node's apps and the account's zones.
func routeFromForm(f formData, r store.TunnelRoute, apps []store.NodeApp, zones []cloudflare.Zone) store.TunnelRoute {
	sub := strings.ToLower(strings.TrimSpace(f.Get("subdomain")))
	if sub != "" && sub != apexName && !validSubdomain(sub) {
		f.Errors["subdomain"] = "Use letters, digits and hyphens, with dots between names (e.g. shop or dev.shop), or leave it empty for the domain itself."
	}
	zone := f.Get("zone")
	r.ZoneID, r.ZoneName = "", ""
	for _, z := range zones {
		if z.Name == zone {
			r.ZoneID, r.ZoneName = z.ID, z.Name
		}
	}
	if r.ZoneID == "" {
		f.Errors["zone"] = "Choose one of the domains the API token can edit."
	}
	r.Hostname = joinHost(sub, r.ZoneName)
	if len(r.Hostname) > 253 {
		f.Errors["subdomain"] = "The hostname is too long."
	}
	svc := f.Get("service")
	r.ProjectID, r.Env, r.Scheme, r.Port, r.NoVerify, r.TunnelOnly = 0, "", "http", 0, false, false
	if svc == "local" {
		r.Scheme = f.Get("scheme")
		if r.Scheme != "https" {
			r.Scheme = "http"
		}
		p, err := strconv.Atoi(strings.TrimSpace(f.Get("port")))
		if err != nil || p < 1 || p > 65535 {
			f.Errors["port"] = "Enter a port from 1 to 65535."
		}
		r.Port = p
		r.NoVerify = r.Scheme == "https" && f.Get("no_verify") == "on"
		return r
	}
	found := false
	for _, a := range apps {
		if svc == fmt.Sprintf("app:%d:%s", a.ProjectID, a.Env) {
			r.ProjectID, r.Env, found = a.ProjectID, a.Env, true
		}
	}
	if !found {
		f.Errors["service"] = "Choose an app deployed on this node, or a local port."
	}
	r.TunnelOnly = f.Get("tunnel_only") == "on"
	return r
}

// routeFormValues is the form of a saved route.
func routeFormValues(r store.TunnelRoute) formData {
	f := formData{Values: url.Values{}, Errors: formErrors{}}
	sub := ""
	if r.Hostname != r.ZoneName {
		sub = strings.TrimSuffix(r.Hostname, "."+r.ZoneName)
	}
	f.Values.Set("subdomain", sub)
	f.Values.Set("zone", r.ZoneName)
	if r.App() {
		f.Values.Set("service", fmt.Sprintf("app:%d:%s", r.ProjectID, r.Env))
	} else {
		f.Values.Set("service", "local")
		f.Values.Set("scheme", r.Scheme)
		f.Values.Set("port", strconv.Itoa(r.Port))
	}
	for k, on := range map[string]bool{"no_verify": r.NoVerify, "tunnel_only": r.TunnelOnly} {
		if on {
			f.Values.Set(k, "on")
		}
	}
	return f
}

// handleTunnelForm re-renders the route form when its service changes.
// Nothing is saved.
func (s *Server) handleTunnelForm(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	f := newForm(r)
	f.Values.Del("csrf_token")
	v := s.nodeViewOf(r, n, "tunnels")
	c, _ := s.cfClient(r.Context())
	cctx, cancel := context.WithTimeout(r.Context(), cloudflareTimeout)
	defer cancel()
	v.Tunnel.Form = s.routeForm(cctx, c, v.Apps, f)
	v.Tunnel.Form.Edit, _ = strconv.ParseInt(f.Get("edit"), 10, 64)
	s.fragment(w, r, http.StatusOK, "node", "node-tunnel-form", v)
}

// handleTunnelRouteSave adds a route (POST .../tunnels/routes) or saves
// one (POST .../tunnels/routes/{rid}).
func (s *Server) handleTunnelRouteSave(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	back := "/nodes/" + itoa64(n.ID) + "/tunnels"
	var old store.TunnelRoute
	if r.PathValue("rid") != "" {
		rid, ok := pathID(r, "rid")
		if !ok {
			s.notFound(w, r)
			return
		}
		var err error
		if old, err = s.store.GetRoute(ctx, rid); err != nil || old.NodeID != n.ID {
			s.notFound(w, r)
			return
		}
	}
	t, err := s.store.GetTunnel(ctx, n.ID)
	c, cerr := s.cfClient(ctx)
	if err != nil || t.State != store.TunnelOn || c == nil || cerr != nil {
		s.setFlash(w, r, "error", "Routes can be changed only while the tunnel is on and the Cloudflare API token is set.")
		s.redirect(w, r, back)
		return
	}
	cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	apps, _ := s.store.NodeApps(ctx, n.ID)
	zones, zerr := s.zones(cctx, c)
	f := newForm(r)
	rt := routeFromForm(f, old, apps, zones)
	rt.NodeID = n.ID
	if zerr != nil {
		f.Errors["_"] = "The zones could not be listed: " + zerr.Error()
	}
	if !f.Errors.any() {
		if other, err := s.hostnameTaken(ctx, rt.Hostname, old.ID); err != nil || other {
			f.Errors["subdomain"] = rt.Hostname + " is already routed by a tunnel."
		}
	}
	if !f.Errors.any() {
		recID, err := c.EnsureCNAME(cctx, rt.ZoneID, rt.ZoneName, rt.Hostname, t.TunnelID)
		var re *cloudflare.RecordExistsError
		switch {
		case errors.As(err, &re):
			f.Errors["subdomain"] = re.Error()
		case err != nil:
			f.Errors["_"] = "The DNS record could not be created: " + err.Error()
		default:
			rt.DNSRecordID, rt.DNSState, rt.DNSError = recID, store.DNSOK, ""
		}
	}
	if f.Errors.any() {
		v := s.nodeViewOf(r, n, "tunnels")
		v.Tunnel = s.tunnelTab(r, n, v.Apps, true)
		v.Tunnel.Form = s.routeForm(cctx, c, v.Apps, f)
		v.Tunnel.Form.Edit = old.ID
		v.Tunnel.FormOpen = true
		s.page(w, r, http.StatusUnprocessableEntity, "node", "nodes", n.Name, v)
		return
	}
	if old.ID != 0 && old.Hostname != rt.Hostname && old.DNSRecordID != "" {
		if err := c.DeleteRecord(cctx, old.ZoneID, old.DNSRecordID); err != nil {
			s.log.Warn("delete old route record", "route", old.ID, "err", err)
		}
	}
	// Tunnel only moves the health check to the hostname; ending it (or
	// moving the route) puts the old URL back.
	if old.TunnelOnly && (!rt.TunnelOnly || old.ProjectID != rt.ProjectID || old.Env != rt.Env || old.Hostname != rt.Hostname) {
		s.restoreHealth(ctx, old)
		rt.PrevHealth = ""
	}
	saved, err := s.store.SaveRoute(ctx, rt)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			s.setFlash(w, r, "error", rt.Hostname+" is already routed by a tunnel.")
			s.redirect(w, r, back)
			return
		}
		s.storeError(w, r, err)
		return
	}
	if saved.TunnelOnly {
		s.moveHealth(ctx, saved)
	}
	switch err := s.pushIngress(cctx, c, t.TunnelID, n.ID); {
	case err != nil:
		s.setFlash(w, r, "error", "The route was saved, but the tunnel could not be updated: "+err.Error())
	case s.routeStopped(ctx, saved) != "":
		// Issues #162, #194: the record was made to check the name; the route
		// of a stopped app keeps none until the app runs again.
		_ = s.applyTunnel(cctx, n.ID)
		s.setFlash(w, r, "ok", "Route "+saved.Hostname+" saved. It takes effect once the app runs again: "+s.routeStopped(ctx, saved)+".")
	default:
		s.setFlash(w, r, "ok", "Route "+saved.Hostname+" saved.")
	}
	if old.TunnelOnly != saved.TunnelOnly || (old.TunnelOnly && old.ProjectID != saved.ProjectID) {
		s.tunnelFirewall(n.ID)
	}
	verb := "added"
	if old.ID != 0 {
		verb = "changed"
	}
	_ = s.store.AddEvent(ctx, 0, "info", "node.tunnel", fmt.Sprintf("Tunnel route %s %s on node %s (%s)", saved.Hostname, verb, n.Name, s.routeService(ctx, saved)))
	s.redirect(w, r, back)
}

// hostnameTaken reports whether another route uses the hostname.
func (s *Server) hostnameTaken(ctx context.Context, host string, except int64) (bool, error) {
	return s.store.RouteHostnameTaken(ctx, host, except)
}

// moveHealth points a tunnel-only app's health check at its hostname,
// keeping the path, and remembers the old URL on the route.
func (s *Server) moveHealth(ctx context.Context, r store.TunnelRoute) {
	cfg, err := s.store.GetDeployConfig(ctx, r.ProjectID)
	if err != nil {
		return
	}
	cur := cfg.HealthFor(r.Env)
	if cur == "" {
		return
	}
	u, err := url.Parse(cur)
	if err != nil || u.Host == r.Hostname {
		return
	}
	next := url.URL{Scheme: "https", Host: r.Hostname, Path: u.Path, RawQuery: u.RawQuery}
	if next.Path == "" {
		next.Path = "/"
	}
	if err := s.store.SetHealthURL(ctx, r.ProjectID, r.Env, next.String()); err != nil {
		return
	}
	r.PrevHealth = cur
	_, _ = s.store.SaveRoute(ctx, r)
	_ = s.store.AddProjectEvent(ctx, r.ProjectID, "info", "deploy.settings",
		fmt.Sprintf("The %s health check URL moved to %s: the app's public port is closed (tunnel only)", r.Env, next.String()))
}

// restoreHealth puts back the health URL a tunnel-only route replaced, if
// the environment still checks the route's hostname.
func (s *Server) restoreHealth(ctx context.Context, r store.TunnelRoute) {
	if !r.App() || r.PrevHealth == "" {
		return
	}
	cfg, err := s.store.GetDeployConfig(ctx, r.ProjectID)
	if err != nil {
		return
	}
	u, err := url.Parse(cfg.HealthFor(r.Env))
	if err != nil || u.Host != r.Hostname {
		return
	}
	if s.store.SetHealthURL(ctx, r.ProjectID, r.Env, r.PrevHealth) == nil {
		_ = s.store.AddProjectEvent(ctx, r.ProjectID, "info", "deploy.settings",
			fmt.Sprintf("The %s health check URL is %s again (the route %s no longer closes the public port)", r.Env, r.PrevHealth, r.Hostname))
	}
}

// handleTunnelRouteDelete deletes a route and its DNS record.
func (s *Server) handleTunnelRouteDelete(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	back := "/nodes/" + itoa64(n.ID) + "/tunnels"
	rid, ok := pathID(r, "rid")
	if !ok {
		s.notFound(w, r)
		return
	}
	rt, err := s.store.GetRoute(ctx, rid)
	if err != nil || rt.NodeID != n.ID {
		s.notFound(w, r)
		return
	}
	c, err := s.cfClient(ctx)
	if err != nil || c == nil {
		s.setFlash(w, r, "error", "Routes can be deleted only while the Cloudflare API token is set.")
		s.redirect(w, r, back)
		return
	}
	cctx, cancel := context.WithTimeout(ctx, cloudflareTimeout)
	defer cancel()
	if err := c.DeleteRecord(cctx, rt.ZoneID, rt.DNSRecordID); err != nil {
		s.setFlash(w, r, "error", "The DNS record of "+rt.Hostname+" could not be deleted: "+err.Error())
		s.redirect(w, r, back)
		return
	}
	s.restoreHealth(ctx, rt)
	if err := s.store.DeleteRoute(ctx, rt.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	if t, err := s.store.GetTunnel(ctx, n.ID); err == nil && t.State == store.TunnelOn && t.TunnelID != "" {
		if err := s.pushIngress(cctx, c, t.TunnelID, n.ID); err != nil {
			s.setFlash(w, r, "error", "The route was deleted, but the tunnel could not be updated: "+err.Error())
		}
	}
	if rt.TunnelOnly {
		s.tunnelFirewall(n.ID)
	}
	_ = s.store.AddEvent(ctx, 0, "info", "node.tunnel", "Tunnel route "+rt.Hostname+" deleted from node "+n.Name)
	s.redirect(w, r, back)
}

// tunnelsAfterDeploySave follows a project's apps after its deployment
// settings change: routes move with an app to its environment's new node
// (and are deleted when the environment has no node), and the tunnels
// involved are updated (a changed port too).
func (s *Server) tunnelsAfterDeploySave(projectID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.chatCtx), 5*time.Minute)
	defer cancel()
	routes, err := s.store.ProjectRoutes(ctx, projectID)
	if err != nil || len(routes) == 0 {
		return
	}
	cfg, err := s.store.GetDeployConfig(ctx, projectID)
	if err != nil {
		return
	}
	c, _ := s.cfClient(ctx)
	nodes := map[int64]bool{}
	for _, r := range routes {
		nodes[r.NodeID] = true
		want := cfg.NodeFor(r.Env)
		switch {
		case want == r.NodeID:
		case want == 0:
			if c != nil {
				_ = c.DeleteRecord(ctx, r.ZoneID, r.DNSRecordID)
			}
			s.restoreHealth(ctx, r)
			_ = s.store.DeleteRoute(ctx, r.ID)
			_ = s.store.AddProjectEvent(ctx, projectID, "info", "node.tunnel", "Tunnel route "+r.Hostname+" deleted: the "+r.Env+" environment has no node")
		default:
			r.NodeID, r.DNSState, r.DNSError = want, store.DNSPending, ""
			if _, err := s.store.SaveRoute(ctx, r); err == nil {
				nodes[want] = true
				_ = s.store.AddProjectEvent(ctx, projectID, "info", "node.tunnel", fmt.Sprintf("Tunnel route %s moved with the %s app to node #%d", r.Hostname, r.Env, want))
				if t, err := s.store.GetTunnel(ctx, want); r.TunnelOnly && (err != nil || t.State != store.TunnelOn) {
					_ = s.store.AddProjectEvent(ctx, projectID, "warn", "node.tunnel", fmt.Sprintf(
						"Node #%d has no working tunnel: %s has no DNS record until its tunnel is turned on, so the %s health check URL (%s) fails until then. The app's port stays open there meanwhile.",
						want, r.Hostname, r.Env, cfg.HealthFor(r.Env)))
				}
			}
		}
	}
	for id := range nodes {
		if err := s.applyTunnel(ctx, id); err != nil {
			s.log.Warn("update tunnel after deployment settings", "node", id, "err", err)
		}
		s.tunnelFirewall(id)
	}
}

// tunnelsForgetProject deletes the DNS records of a project's routes
// before the project (and, by cascade, the routes) is deleted, and returns
// the nodes whose tunnels must be updated afterwards.
func (s *Server) tunnelsForgetProject(ctx context.Context, projectID int64) []int64 {
	routes, err := s.store.ProjectRoutes(ctx, projectID)
	if err != nil || len(routes) == 0 {
		return nil
	}
	c, _ := s.cfClient(ctx)
	seen := map[int64]bool{}
	var nodes []int64
	for _, r := range routes {
		if c != nil {
			if err := c.DeleteRecord(ctx, r.ZoneID, r.DNSRecordID); err != nil {
				s.log.Warn("delete tunnel route record", "route", r.ID, "err", err)
			}
		}
		if !seen[r.NodeID] {
			seen[r.NodeID] = true
			nodes = append(nodes, r.NodeID)
		}
	}
	return nodes
}

// tunnelOnConnect reinstalls cloudflared when a node with a working tunnel
// connects running another version than the pinned one.
func (s *Server) tunnelOnConnect(nodeID int64) {
	ctx := context.WithoutCancel(s.chatCtx)
	t, err := s.store.GetTunnel(ctx, nodeID)
	if err != nil || t.State != store.TunnelOn || t.Version == deploy.CloudflaredVersion {
		return
	}
	if _, err := s.store.StartTunnel(ctx, nodeID, t.Name); err != nil {
		return
	}
	_ = s.store.AddEvent(ctx, 0, "info", "node.tunnel", fmt.Sprintf("Updating cloudflared on node #%d from %s to %s", nodeID, t.Version, deploy.CloudflaredVersion))
	s.installTunnel(nodeID)
}

// ---- Settings --------------------------------------------------------

func (s *Server) cloudflareSettingsView(ctx context.Context) cloudflareSettingsView {
	c, _ := s.store.Cloudflare(ctx)
	v := cloudflareSettingsView{AccountID: c.AccountID, TokenSet: c.Token != ""}
	if ts, err := s.store.ListTunnels(ctx); err == nil {
		v.Tunnels = len(ts)
	}
	return v
}

// handleCloudflareSave saves the Cloudflare account and API token.
func (s *Server) handleCloudflareSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	acc := strings.ToLower(strings.TrimSpace(r.PostFormValue("cf_account")))
	tok := strings.TrimSpace(r.PostFormValue("cf_token"))
	clear := r.PostFormValue("cf_clear") == "on"
	fail := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, "/settings#cloudflare")
	}
	if acc != "" && !cloudflare.ValidAccountID(acc) {
		fail("The Cloudflare account ID is the 32-character hexadecimal ID on the account's overview page.")
		return
	}
	if tok != "" && (len(tok) < 20 || len(tok) > 200 || strings.ContainsAny(tok, " \t\r\n")) {
		fail("That does not look like a Cloudflare API token.")
		return
	}
	if err := s.store.SetSetting(ctx, store.SettingCloudflareAccount, acc); err != nil {
		s.serverError(w, r, err)
		return
	}
	switch {
	case clear:
		tok = ""
		fallthrough
	case tok != "":
		if err := s.store.SetSetting(ctx, store.SettingCloudflareToken, tok); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.cfZones.mu.Lock()
	s.cfZones.key = ""
	s.cfZones.mu.Unlock()
	note := "Cloudflare settings saved"
	if clear {
		note = "Cloudflare API token removed"
	}
	_ = s.store.AddEvent(ctx, 0, "info", "settings.cloudflare", note)
	s.setFlash(w, r, "ok", note+".")
	s.redirect(w, r, "/settings#cloudflare")
}

// handleCloudflareTest checks the saved token: it may list the account's
// zones and tunnels.
func (s *Server) handleCloudflareTest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), cloudflareTimeout)
	defer cancel()
	c, err := s.cfClient(ctx)
	res := func(ok bool, msg string) {
		s.fragment(w, r, http.StatusOK, "settings", "cloudflare-test", connTestData{OK: ok, Message: msg})
	}
	switch {
	case err != nil:
		res(false, err.Error())
		return
	case c == nil:
		res(false, "Save an account ID and API token first.")
		return
	}
	if err := c.CheckTunnels(ctx); err != nil {
		res(false, "The token can't read the account's tunnels: "+err.Error())
		return
	}
	zs, err := c.Zones(ctx)
	if err != nil {
		res(false, "The token can't list zones: "+err.Error())
		return
	}
	if len(zs) == 0 {
		res(false, "The token works, but it can't see any active zone of the account: give it Zone · DNS · Edit and Zone · Zone · Read.")
		return
	}
	names := make([]string, len(zs))
	for i, z := range zs {
		names[i] = z.Name
	}
	res(true, "The token works. Zones it can use: "+strings.Join(names, ", ")+".")
}
