package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/cloudflare"
	"copperforge/internal/cloudflare/cftest"
	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// tunnelEnv is a deployed project on prod-1 with the fake Cloudflare API
// configured in Settings.
func tunnelEnv(t *testing.T) (*testEnv, *authed, *cftest.Fake, int64, int64, *webNodes) {
	t.Helper()
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, w := deployProject(t, e, a)
	f := cftest.New(t)
	e.srv.cfBase = f.URL
	if rec := a.post("/settings/cloudflare", url.Values{"cf_account": {cftest.Account}, "cf_token": {cftest.Token}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save cloudflare: %d %s", rec.Code, rec.Body)
	}
	cfg, _ := e.store.GetDeployConfig(context.Background(), pid)
	return e, a, f, pid, cfg.ProdNodeID, w
}

func waitTunnel(t *testing.T, e *testEnv, node int64, state string) store.NodeTunnel {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		tun, err := e.store.GetTunnel(context.Background(), node)
		if state == "" && errors.Is(err, store.ErrNotFound) {
			return tun
		}
		if err == nil && tun.State == state {
			return tun
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel of node %d: want %q, have %+v (%v)", node, state, tun, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTunnelLifecycle(t *testing.T) {
	ctx := context.Background()
	e, a, f, pid, node, w := tunnelEnv(t)
	nodePath := "/nodes/" + itoa(node) + "/tunnels"

	if body := a.get(nodePath).Body.String(); !strings.Contains(body, "Turn on tunnel") || !strings.Contains(body, "lingering") {
		t.Fatalf("off state:\n%s", body)
	}
	if rec := a.post(nodePath+"/on", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("turn on: %d %s", rec.Code, rec.Body)
	}
	tun := waitTunnel(t, e, node, store.TunnelOn)
	if body := a.get(nodePath).Body.String(); strings.Contains(body, `hx-select="#node-tunnels"`) || !strings.Contains(body, `id="node-tunnel-routes"`) {
		t.Fatal("tab still polls, or shows no routes card, once the tunnel is on")
	}
	if tun.Version != "2026.11.2" || tun.TunnelID == "" {
		t.Fatalf("tunnel = %+v", tun)
	}
	if _, ok := f.Tunnel("copperforge-prod-1-" + itoa(node)); !ok {
		t.Fatal("no tunnel in Cloudflare")
	}
	var install *nodeproto.AppExec
	for _, x := range w.all() {
		if strings.Contains(x.Script, "cloudflared") {
			install = &x
		}
	}
	if install == nil || !strings.Contains(strings.Join(install.Env, " "), "COPPERFORGE_TUNNEL_TOKEN=eyJ") {
		t.Fatalf("install exec: %+v", install)
	}
	if cfg := e.srv.nodeSetupConfig(ctx, mustNode(t, e, node)); !cfg.Tunnel {
		t.Fatal("setup config of a tunnel node does not linger")
	}

	f.SetStatus(tun.TunnelID, "healthy")
	body := a.get(nodePath).Body.String()
	if !strings.Contains(body, "connected") || !strings.Contains(body, "fra06") || !strings.Contains(body, "example.net") {
		t.Fatalf("healthy tab:\n%s", body)
	}

	// The app gets a public port and a health check through it.
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(node)}, "deploy_dir": {"shop"}, "block_on": {"medium"}, "static_port": {"8443"},
		"health_url": {"http://203.0.113.10:8443/healthz"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0)) // the port is the template's (issue #143)
	hasPort := func() bool {
		for _, p := range e.srv.nodeSetupConfig(ctx, mustNode(t, e, node)).ExtraPorts {
			if p.Port == 8443 {
				return true
			}
		}
		return false
	}
	if !hasPort() {
		t.Fatal("app port not open before the tunnel route")
	}

	// A name with someone else's record is refused, nothing saved.
	f.AddRecord("zone1", "A", "shop.example.com", "198.51.100.7", "")
	app := "app:" + itoa(pid) + ":prod"
	rec := a.post(nodePath+"/routes", url.Values{"subdomain": {"shop"}, "zone": {"example.com"}, "service": {app}, "tunnel_only": {"on"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "did not create") {
		t.Fatalf("clash: %d\n%s", rec.Code, rec.Body)
	}

	fw := w.firewallCount()
	rec = a.post(nodePath+"/routes", url.Values{"subdomain": {"Store"}, "zone": {"example.com"}, "service": {app}, "tunnel_only": {"on"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("add app route: %d %s", rec.Code, rec.Body)
	}
	w.waitFirewalls(t, fw+1) // the port closes right away
	r, ok := f.RecordByName("store.example.com")
	if !ok || r.Content != tun.TunnelID+".cfargotunnel.com" || r.Comment != cloudflare.RecordComment {
		t.Fatalf("record = %+v", r)
	}
	ing := f.Ingress(tun.TunnelID)
	if len(ing) != 2 || ing[0]["hostname"] != "store.example.com" || ing[0]["service"] != "http://localhost:8443" {
		t.Fatalf("ingress = %v", ing)
	}
	if hasPort() {
		t.Fatal("tunnel-only app port still open")
	}
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	if cfg.HealthURL != "https://store.example.com/healthz" {
		t.Fatalf("health URL = %q", cfg.HealthURL)
	}
	if body := a.get("/projects/" + itoa(pid) + "/deploy").Body.String(); !strings.Contains(body, "https://store.example.com") {
		t.Fatal("Deploy tab does not show the tunnel hostname")
	}
	if body := a.get("/nodes/" + itoa(node)).Body.String(); !strings.Contains(body, "store.example.com") {
		t.Fatal("Info tab does not show the tunnel hostname")
	}

	rec = a.post(nodePath+"/routes", url.Values{"subdomain": {"grafana"}, "zone": {"example.net"}, "service": {"local"}, "scheme": {"https"},
		"port": {"3000"}, "no_verify": {"on"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("add local route: %d %s", rec.Code, rec.Body)
	}
	ing = f.Ingress(tun.TunnelID)
	if len(ing) != 3 || ing[0]["hostname"] != "grafana.example.net" || ing[0]["service"] != "https://localhost:3000" || ing[0]["originRequest"] == nil {
		t.Fatalf("ingress = %v", ing)
	}
	for _, bad := range []url.Values{
		{"subdomain": {"-x"}, "zone": {"example.com"}, "service": {"local"}, "port": {"80"}},
		{"subdomain": {"x"}, "zone": {"evil.org"}, "service": {"local"}, "port": {"80"}},
		{"subdomain": {"x"}, "zone": {"example.com"}, "service": {"local"}, "port": {"0"}},
		{"subdomain": {"x"}, "zone": {"example.com"}, "service": {"app:999:prod"}},
		{"subdomain": {"grafana"}, "zone": {"example.net"}, "service": {"local"}, "port": {"80"}},
	} {
		if rec := a.post(nodePath+"/routes", bad); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%v: %d", bad, rec.Code)
		}
	}

	// An empty name routes the domain itself (issue #151), beside the
	// domain's mail records; editing it shows the name empty again.
	f.AddRecord("zone2", "MX", "example.net", "mail.example.org", "")
	rec = a.post(nodePath+"/routes", url.Values{"subdomain": {""}, "zone": {"example.net"}, "service": {"local"}, "port": {"8081"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("add apex route: %d %s", rec.Code, rec.Body)
	}
	ing = f.Ingress(tun.TunnelID)
	apexIngress := false
	for _, r := range ing {
		apexIngress = apexIngress || (r["hostname"] == "example.net" && r["service"] == "http://localhost:8081")
	}
	if len(ing) != 4 || !apexIngress {
		t.Fatalf("ingress = %v", ing)
	}
	apexCNAME := false
	for _, r := range f.Records {
		apexCNAME = apexCNAME || (r.Name == "example.net" && r.Type == "CNAME" && r.Comment == cloudflare.RecordComment)
	}
	if !apexCNAME {
		t.Fatal("no CNAME record at the apex")
	}
	if rec := a.post(nodePath+"/routes", url.Values{"subdomain": {"@"}, "zone": {"example.net"}, "service": {"local"}, "port": {"8082"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a second apex route: %d", rec.Code)
	}
	routes, _ := e.store.NodeRoutes(ctx, node)
	for _, r := range routes {
		if r.Hostname == "example.net" {
			if got := routeFormValues(r).Get("subdomain"); got != "" {
				t.Fatalf("apex route edits as name %q", got)
			}
		}
	}

	// Deleting the app route removes its record, reopens the port and
	// puts the health URL back.
	routes, _ = e.store.NodeRoutes(ctx, node)
	var appRoute store.TunnelRoute
	for _, r := range routes {
		if r.App() {
			appRoute = r
		}
	}
	fw = w.firewallCount()
	if rec := a.post(nodePath+"/routes/"+itoa(appRoute.ID)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete route: %d", rec.Code)
	}
	w.waitFirewalls(t, fw+1) // and opens again
	if _, ok := f.RecordByName("store.example.com"); ok {
		t.Fatal("record not deleted")
	}
	if cfg, _ := e.store.GetDeployConfig(ctx, pid); cfg.HealthURL != "http://203.0.113.10:8443/healthz" {
		t.Fatalf("health URL not restored: %q", cfg.HealthURL)
	}
	if !hasPort() {
		t.Fatal("port not reopened")
	}
	if _, ok := f.RecordByName("shop.example.com"); !ok {
		t.Fatal("a record Copperforge did not create was touched")
	}

	// Turning off removes cloudflared, the records and the tunnel.
	if rec := a.post(nodePath+"/off", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("turn off: %d", rec.Code)
	}
	waitTunnel(t, e, node, "")
	if _, ok := f.Tunnel("copperforge-prod-1-" + itoa(node)); ok {
		t.Fatal("tunnel not deleted in Cloudflare")
	}
	if _, ok := f.RecordByName("grafana.example.net"); ok {
		t.Fatal("route record not deleted")
	}
	removed := false
	for _, x := range w.all() {
		removed = removed || strings.Contains(x.Script, "cloudflared removed")
	}
	if !removed {
		t.Fatal("cloudflared not removed from the node")
	}
}

func (w *webNodes) firewallCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.firewalls
}

func (w *webNodes) waitFirewalls(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for w.firewallCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("firewall applied %d times, want at least %d", w.firewallCount(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustNode(t *testing.T, e *testEnv, id int64) store.Node {
	t.Helper()
	n, err := e.store.GetNode(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestTunnelRoutesFollowApp: a route moves with its app to another node,
// and goes with its project.
func TestTunnelRoutesFollowApp(t *testing.T) {
	ctx := context.Background()
	e, a, f, pid, node, _ := tunnelEnv(t)
	nodePath := "/nodes/" + itoa(node) + "/tunnels"
	a.post(nodePath+"/on", nil)
	tun := waitTunnel(t, e, node, store.TunnelOn)
	if rec := a.post(nodePath+"/routes", url.Values{"subdomain": {"shop"}, "zone": {"example.com"}, "service": {"app:" + itoa(pid) + ":prod"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add route: %d %s", rec.Code, rec.Body)
	}
	other, _ := approvedNode(t, e, "prod-2", store.NodeProd)
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(other)}, "deploy_dir": {"shop"}, "block_on": {"medium"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("move app: %d %s", rec.Code, rec.Body)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		routes, _ := e.store.ProjectRoutes(ctx, pid)
		if len(routes) == 1 && routes[0].NodeID == other && routes[0].DNSState == store.DNSPending {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("route did not move: %+v", routes)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// prod-2 has no tunnel: the record waits for one, and prod-1's tunnel
	// no longer routes the app.
	if _, ok := f.RecordByName("shop.example.com"); ok {
		t.Fatal("record still points at the old node's tunnel")
	}
	for _, rule := range f.Ingress(tun.TunnelID) {
		if rule["hostname"] == "shop.example.com" {
			t.Fatal("old tunnel still routes the app")
		}
	}

	if rec := a.post("/projects/"+itoa(pid)+"/delete", url.Values{"confirm": {"Shop"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete project: %d", rec.Code)
	}
	if routes, _ := e.store.NodeRoutes(ctx, other); len(routes) != 0 {
		t.Fatalf("routes left after the project: %+v", routes)
	}
}

func TestCloudflareSettings(t *testing.T) {
	e, a, f, _, node, _ := tunnelEnv(t)
	body := a.get("/settings").Body.String()
	if !strings.Contains(body, cftest.Account) || strings.Contains(body, cftest.Token) || !strings.Contains(body, "configured") {
		t.Fatal("settings card wrong or shows the token")
	}
	rec := a.post("/settings/cloudflare/test", nil)
	if !strings.Contains(rec.Body.String(), "example.com, example.net") {
		t.Fatalf("test: %s", rec.Body)
	}
	if rec := a.post("/settings/cloudflare", url.Values{"cf_account": {"nope"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("bad account: %d", rec.Code)
	}
	if c, _ := e.store.Cloudflare(context.Background()); c.AccountID != cftest.Account {
		t.Fatal("an invalid account ID was saved")
	}
	a.post("/settings/cloudflare", url.Values{"cf_account": {cftest.Account}, "cf_clear": {"on"}})
	if body := a.get("/nodes/" + itoa(node) + "/tunnels").Body.String(); !strings.Contains(body, "not configured") {
		t.Fatalf("no token state:\n%s", body)
	}
	if rec := a.post("/nodes/"+itoa(node)+"/tunnels/on", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("turn on without token: %d", rec.Code)
	}
	if _, err := e.store.GetTunnel(context.Background(), node); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("a tunnel was started without a token")
	}
	_ = f
}
