package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/store"
)

// TestDevParkedWhenSameAsProd checks issue #162: once a prod deployment
// leaves prod on dev's commit, the dev app is stopped by the fixed script
// and its tunnel route leaves the tunnel (DNS record removed, route kept);
// the next dev deployment brings the route back.
func TestDevParkedWhenSameAsProd(t *testing.T) {
	ctx := context.Background()
	e, a, f, pid, prod, w := tunnelEnv(t)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(prod)}, "dev_node": {itoa(dev)}, "dev_port": {"8081"}, "deploy_dir": {"shop"}, "block_on": {"medium"},
		"static_port": {"8443"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0))
	devTunnels := "/nodes/" + itoa(dev) + "/tunnels"
	if rec := a.post(devTunnels+"/on", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("tunnel on: %d", rec.Code)
	}
	tun := waitTunnel(t, e, dev, store.TunnelOn)
	if rec := a.post(devTunnels+"/routes", url.Values{"subdomain": {"dev-shop"}, "zone": {"example.com"},
		"service": {"app:" + itoa(pid) + ":dev"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add dev route: %d %s", rec.Code, rec.Body)
	}
	routed := func() bool {
		for _, r := range f.Ingress(tun.TunnelID) {
			if r["hostname"] == "dev-shop.example.com" {
				return true
			}
		}
		return false
	}
	if !routed() {
		t.Fatal("dev route not in the tunnel")
	}
	tab := "/projects/" + itoa(pid) + "/deploy"
	deployDev := func() {
		t.Helper()
		rec := a.post(tab+"/dev", url.Values{"confirm": {"yes"}})
		if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
			t.Fatalf("dev deployment: %+v", d)
		}
	}
	deployDev()
	// Issue #192: the event names the environment.
	waitUntil(t, "the dev deployment's event", func() bool {
		k := eventKinds(t, e, pid)
		return strings.Contains(k, " to dev succeeded") && !strings.Contains(k, " to production succeeded")
	})
	parked := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if cfg, _ := e.store.GetDeployConfig(ctx, pid); cfg.DevParked == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("dev parked != %v", want)
			}
		}
	}
	stops := func() int {
		n := 0
		for _, x := range w.all() {
			if x.Script == deploy.AppStopScript && x.Dir == "shop" {
				n++
			}
		}
		return n
	}

	// Promoting deploys prod on dev's commit: dev is parked.
	e.fake.Respond = reviewReply(`{"summary":"Fine.","findings":[]}`)
	rec := a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
		t.Fatalf("prod deployment: %+v", d)
	}
	waitUntil(t, "the prod deployment's event", func() bool {
		return strings.Contains(eventKinds(t, e, pid), " to production succeeded")
	})
	parked(true)
	if stops() != 1 {
		t.Fatalf("stop execs: %d", stops())
	}
	// The tunnel follows just after dev is marked as parked.
	routeOut := func() bool {
		_, dns := f.RecordByName("dev-shop.example.com")
		routes, _ := e.store.NodeRoutes(ctx, dev)
		return !routed() && !dns && len(routes) == 1 && strings.Contains(routes[0].DNSError, "same commit as prod")
	}
	waitUntil(t, "parked dev route out of the tunnel and DNS", routeOut)
	if body := a.get(tab).Body.String(); !strings.Contains(body, "stopped: same commit as prod") {
		t.Error("the Environments card does not say dev is stopped")
	}
	// Re-applying the tunnel (a route save, a reconnect) keeps it out.
	if err := e.srv.applyTunnel(ctx, dev); err != nil || routed() {
		t.Fatalf("re-apply while parked: routed %v, %v", routed(), err)
	}

	// The next dev deployment unparks and restores the route.
	deployDev()
	parked(false)
	if !routed() {
		t.Fatal("dev route not restored")
	}
	if _, ok := f.RecordByName("dev-shop.example.com"); !ok {
		t.Fatal("dev route's DNS record not restored")
	}

	// Prod redeployed on dev's commit parks dev again; a dev deployment
	// that then fails (a blocked review) leaves it parked, routes out.
	rec = a.post(tab+"/run", url.Values{"confirm": {"yes"}})
	if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
		t.Fatalf("prod redeploy: %+v", d)
	}
	parked(true)
	waitUntil(t, "route out after the prod redeploy", routeOut)
	commitToMain(t, e, pid, "agentflow/run-2", "README.md", "more\n")
	e.fake.Respond = reviewReply(`{"summary":"Bad.","findings":[{"severity":"critical","title":"Secret in repo","location":"a","detail":"d"}]}`)
	id, err := e.srv.devDeploy(ctx, pid, true)
	if err != nil {
		t.Fatal(err)
	}
	if d := e.waitDeployment(id); d.Status == store.DeploySucceeded {
		t.Fatalf("blocked dev deployment succeeded: %+v", d)
	}
	for deadline := time.Now().Add(30 * time.Second); stops() < 3; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("dev not parked again after the failed deployment (stops %d)", stops())
		}
	}
	parked(true)
	waitUntil(t, "route out again after the failed dev deployment", routeOut)

	// Prod redeployed while dev is ahead of it: nothing is parked.
	_ = e.store.SetDevParked(ctx, pid, false)
	e.fake.Respond = reviewReply(`{"summary":"Fine.","findings":[]}`)
	rec = a.post(tab+"/run", url.Values{"confirm": {"yes"}})
	if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
		t.Fatalf("prod redeploy: %+v", d)
	}
	time.Sleep(50 * time.Millisecond)
	if cfg, _ := e.store.GetDeployConfig(ctx, pid); cfg.DevParked || stops() != 3 {
		t.Fatalf("parked while dev is ahead of prod (stops %d)", stops())
	}
}
