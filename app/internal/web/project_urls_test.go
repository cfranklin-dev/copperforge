package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// nodeAt adds an approved node with Docker and its firewall on that
// enrolled from ip.
func nodeAt(t *testing.T, e *testEnv, name, role, ip string) int64 {
	t.Helper()
	ctx := context.Background()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	n, err := e.store.CreateNode(ctx, store.NodeSettings{Name: name, Role: role, Docker: true, Firewall: true}, "tok-"+name)
	if err != nil {
		t.Fatal(err)
	}
	key := nodeproto.EncodePublicKey(pub)
	if _, err := e.store.EnrollNode(ctx, store.Enrollment{Token: "tok-" + name, PublicKey: key, Hostname: name, IP: ip, Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ApproveNode(ctx, n.ID, key); err != nil {
		t.Fatal(err)
	}
	return n.ID
}

// TestProjectURLs checks issue #163: the project's title shows each
// environment's tunnel hostnames and LAN address, prod first, without the
// LAN address of a tunnel-only environment, and marks a parked dev.
func TestProjectURLs(t *testing.T) {
	ctx := context.Background()
	e, a, _, pid, _, _ := tunnelEnv(t)
	page := "/projects/" + itoa(pid)
	if body := a.get(page).Body.String(); strings.Contains(body, `class="project-urls`) {
		t.Fatal("addresses shown before any node with an address")
	}
	prod := nodeAt(t, e, "prod-lan", store.NodeProd, "10.0.0.20")
	dev := nodeAt(t, e, "dev-lan", store.NodeDev, "10.0.0.21")
	if rec := a.post(page+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(prod)}, "dev_node": {itoa(dev)}, "deploy_dir": {"shop"}, "block_on": {"medium"},
		"static_port": {"8443"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0))
	body := a.get(page + "/workflows").Body.String()
	for _, want := range []string{`href="http://10.0.0.20:8443"`, `href="http://10.0.0.21:8443"`} {
		if !strings.Contains(body, want) {
			t.Errorf("header lacks %s", want)
		}
	}
	if strings.Index(body, "10.0.0.20") > strings.Index(body, "10.0.0.21") {
		t.Error("dev listed before prod")
	}

	// A tunnel-only prod route: the hostname, no LAN address.
	nodePath := "/nodes/" + itoa(prod) + "/tunnels"
	a.post(nodePath+"/on", nil)
	waitTunnel(t, e, prod, store.TunnelOn)
	if rec := a.post(nodePath+"/routes", url.Values{"subdomain": {"shop"}, "zone": {"example.com"},
		"service": {"app:" + itoa(pid) + ":prod"}, "tunnel_only": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add route: %d %s", rec.Code, rec.Body)
	}
	body = a.get(page).Body.String()
	if !strings.Contains(body, `href="https://shop.example.com"`) || strings.Contains(body, "10.0.0.20:8443") {
		t.Fatalf("tunnel-only prod addresses wrong")
	}
	// The <deployment> note gives each environment its addresses and
	// variable set (issue #169).
	tp := compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0)
	tp.Services[0].Env = []compose.EnvVar{{Scope: compose.ScopeDev, Key: "SITE_HOST", Value: "shopdev.example.com"}, {Scope: compose.ScopeProd, Key: "SITE_HOST", Value: "shop.example.com"}}
	setTemplate(t, e, pid, tp)
	note := e.store.DeploymentNote(ctx, pid)
	for _, want := range []string{"addresses https://shop.example.com", "addresses http://10.0.0.21:8443", `dev: SITE_HOST="shopdev.example.com"`,
		`prod: SITE_HOST="shop.example.com"`, "all: none", "COPPERFORGE_PUBLIC_URL", "COPPERFORGE_HOSTNAMES", "Never hard-code a hostname"} {
		if !strings.Contains(note, want) {
			t.Errorf("note lacks %q:\n%s", want, note)
		}
	}

	// The deployment page names where the app it deployed answers (issue #167).
	did, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "abc", Branch: "prod",
		Trigger: store.TriggerManual, Target: store.TargetNode, Env: store.EnvProd, NodeID: prod})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishDeployment(ctx, did, store.DeploySucceeded, "", ""); err != nil {
		t.Fatal(err)
	}
	body = a.get("/deployments/" + itoa64(did)).Body.String()
	if !strings.Contains(body, `id="deploy-urls"`) || !strings.Contains(body, "Deployed to") || !strings.Contains(body, `href="https://shop.example.com"`) {
		t.Fatal("deployment page lacks the deployed address")
	}
	// A deployment to a node the environment no longer uses shows none.
	old, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "abc", Branch: "main",
		Trigger: store.TriggerManual, Target: store.TargetNode, Env: store.EnvDev, NodeID: prod})
	if err != nil {
		t.Fatal(err)
	}
	if body := a.get("/deployments/" + itoa64(old)).Body.String(); strings.Contains(body, `id="deploy-urls"`) {
		t.Fatal("address shown for a deployment to another node")
	}

	_ = e.store.SetDevParked(ctx, pid, true)
	if body := a.get(page).Body.String(); !strings.Contains(body, "(stopped: same commit as prod)") {
		t.Fatal("parked dev not marked")
	}
}
