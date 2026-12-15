package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// TestProjectColumns checks issue #194: each account saves its own columns
// of the Projects list, and can go back to the standard ones.
func TestProjectColumns(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}})
	head := func() string {
		body := a.get("/projects").Body.String()
		return body[strings.Index(body, "<thead>"):strings.Index(body, "</thead>")]
	}
	has := func(want, not []string) {
		t.Helper()
		h := head()
		for _, w := range want {
			if !strings.Contains(h, ">"+w+"<") {
				t.Errorf("column %q missing: %s", w, h)
			}
		}
		for _, n := range not {
			if strings.Contains(h, ">"+n+"<") {
				t.Errorf("column %q shown: %s", n, h)
			}
		}
	}
	standard := []string{"Health", "Tunnel URLs", "Local URLs", "Agent action", "Tickets", "Actions"}
	has(standard, []string{"Repository", "Branch", "Workflows"})
	if rec := a.post("/projects/columns", url.Values{"column": {"tickets", "branch", "bogus"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save columns: %d", rec.Code)
	}
	has([]string{"Tickets", "Branch"}, []string{"Health", "Actions", "Workflows"})
	if !strings.Contains(a.get("/projects").Body.String(), "/portal/tickets/new?project_id=") {
		t.Error("no New ticket button")
	}
	a.post("/projects/columns", nil) // none ticked is a choice, too
	has([]string{"Name"}, append(standard, "Branch"))
	a.post("/projects/columns", url.Values{"standard": {"yes"}})
	has(standard, []string{"Branch"})

	// Another administrator has their own.
	ctx := context.Background()
	id, err := e.store.CreateUser(ctx, store.User{Username: "second", Admin: true}, "x")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetProjectColumns(ctx, id, "name,repo"); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.store.ProjectColumns(ctx, id); v != "name,repo" {
		t.Errorf("second's columns = %q", v)
	}
	has(standard, []string{"Repository"})
}

// powerEnv is a project deployed to prod, with a tunnel route for it.
func powerEnv(t *testing.T) (e *testEnv, a *authed, pid int64, w *webNodes, routed func() bool) {
	t.Helper()
	e, a, f, pid, prod, w := tunnelEnv(t)
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(prod)}, "deploy_dir": {"shop"}, "block_on": {"medium"}, "static_port": {"8443"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0))
	a.post("/nodes/"+itoa(prod)+"/tunnels/on", nil)
	tun := waitTunnel(t, e, prod, store.TunnelOn)
	if rec := a.post("/nodes/"+itoa(prod)+"/tunnels/routes", url.Values{"subdomain": {"shop"}, "zone": {"example.com"},
		"service": {"app:" + itoa(pid) + ":prod"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add route: %d %s", rec.Code, rec.Body)
	}
	e.fake.Respond = reviewReply(`{"summary":"Fine.","findings":[]}`)
	rec := a.post("/projects/"+itoa(pid)+"/deploy/promote", url.Values{"confirm": {"yes"}})
	if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
		t.Fatalf("prod deployment: %+v", d)
	}
	waitIdle(t, e, pid)
	return e, a, pid, w, func() bool {
		for _, r := range f.Ingress(tun.TunnelID) {
			if r["hostname"] == "shop.example.com" {
				return true
			}
		}
		return false
	}
}

// waitIdle waits until a deployment's follow-up work has ended.
func waitIdle(t *testing.T, e *testEnv, pid int64) {
	t.Helper()
	waitUntil(t, "the deployment's follow-up", func() bool {
		if !e.srv.dbLocks.tryLock(pid) {
			return false
		}
		e.srv.dbLocks.unlock(pid)
		return true
	})
}

// TestTurnProdOffAndOn checks issue #194: off stops the app with the fixed
// script, takes its route out and holds automatic and promoted
// deployments; Turn on and Redeploy end it.
func TestTurnProdOffAndOn(t *testing.T) {
	ctx := context.Background()
	e, a, pid, w, routed := powerEnv(t)
	base := "/projects/" + itoa(pid) + "/deploy"
	yes := url.Values{"confirm": {"yes"}, "back": {"projects"}}
	ran := func(script string) (n int) {
		for _, x := range w.all() {
			if x.Script == script && x.Dir == "shop" {
				n++
			}
		}
		return n
	}
	off := func() bool { c, _ := e.store.GetDeployConfig(ctx, pid); return c.ProdOff }
	if !routed() {
		t.Fatal("prod not routed")
	}
	a.post(base+"/prod/off", nil)
	if off() || ran(deploy.AppStopScript) != 0 {
		t.Fatal("turned off without confirmation")
	}
	if rec := a.post(base+"/dev/off", yes); rec.Code != http.StatusSeeOther || ran(deploy.AppStopScript) != 0 {
		t.Fatal("an environment without an app was turned off")
	}
	if rec := a.post(base+"/prod/off", yes); rec.Header().Get("Location") != "/projects" {
		t.Fatalf("off: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	if !off() || ran(deploy.AppStopScript) != 1 || routed() {
		t.Fatalf("after off: off %v, stops %d, routed %v", off(), ran(deploy.AppStopScript), routed())
	}
	list := a.get("/projects").Body.String()
	if !strings.Contains(list, "turned off") || !strings.Contains(list, "Turn prod on") || strings.Contains(list, "Production is down") {
		t.Errorf("the list does not show prod as turned off: %s", list)
	}

	// The list's buttons are icons that keep their name (issue #197): as a
	// tooltip, and as the text confirm.js repeats in its popup. The Deploy
	// tab keeps the words.
	for _, name := range []string{"Turn prod on", "Redeploy prod", "New ticket"} {
		if !strings.Contains(list, `title="`+name+`"`) || !strings.Contains(list, `<span class="visually-hidden">`+name+`</span>`) {
			t.Errorf("the list has no named icon button %q", name)
		}
	}
	if b := a.get(base).Body.String(); !strings.Contains(b, ">Turn prod on</button>") {
		t.Error("the Deploy tab's button lost its text")
	}

	// Nothing automatic, and no promotion, brings it back.
	p, _ := e.store.GetProject(ctx, pid)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	last, _ := e.store.LastDeployed(ctx, pid, store.EnvProd)
	if _, err := e.srv.startDeployment(ctx, p, cfg, last.Commit, store.TriggerPull, store.EnvProd); err != store.ErrEnvOff {
		t.Fatalf("pulled deployment while off: %v", err)
	}
	commitToMain(t, e, pid, "agentflow/run-9", "README.md", "more\n")
	a.post(base+"/promote", url.Values{"confirm": {"yes"}})
	if l, _ := e.store.LatestDeployment(ctx, pid, store.EnvProd); l.ID != last.ID || !off() {
		t.Fatal("a promotion deployed a prod that is off")
	}

	// Nor does an MCP client's redeploy: that is an agent's.
	req := httptest.NewRequest(http.MethodPost, base+"/run", strings.NewReader("confirm=yes"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req = withSession(req, &session{Admin: true, MCP: "laptop"})
	req.SetPathValue("id", itoa(pid))
	rec := httptest.NewRecorder()
	e.srv.handleDeployRun(rec, req)
	if f := flashOf(rec); !off() || !strings.Contains(f, "turned off") {
		t.Fatalf("redeploy over MCP: off %v, flash %q", off(), f)
	}
	if note := e.store.DeploymentNote(ctx, pid); !strings.Contains(note, "turned off by an administrator") {
		t.Error("agents are not told that prod is off")
	}

	// Turn on starts the same containers.
	a.post(base+"/prod/on", yes)
	if off() || ran(deploy.AppStartScript) != 1 || !routed() {
		t.Fatalf("after on: off %v, starts %d, routed %v", off(), ran(deploy.AppStartScript), routed())
	}
	// Redeploy turns it on, too.
	a.post(base+"/prod/off", yes)
	if !off() || routed() {
		t.Fatal("not off again")
	}
	rec = a.post(base+"/run", url.Values{"confirm": {"yes"}})
	if d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location"))); d.Status != store.DeploySucceeded {
		t.Fatalf("redeploy: %+v", d)
	}
	if off() || !routed() {
		t.Fatal("Redeploy did not turn prod on")
	}

	// A running deployment refuses both.
	waitIdle(t, e, pid)
	id, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: last.Commit, Env: store.EnvProd, Trigger: store.TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	stops := ran(deploy.AppStopScript)
	a.post(base+"/prod/off", yes)
	if off() || ran(deploy.AppStopScript) != stops {
		t.Fatalf("turned off during deployment #%d", id)
	}
}

// TestAppHealth checks issue #194's background check: two failures in a row
// mean down, only answering addresses are shown, and the list alerts.
func TestAppHealth(t *testing.T) {
	ctx := context.Background()
	e, a, pid, _, _ := powerEnv(t)
	var status atomic.Int32
	status.Store(200)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }))
	defer app.Close()
	// Every address of the app leads to the test server.
	target, _ := url.Parse(app.URL)
	e.srv.deployer.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		r = r.Clone(r.Context())
		r.URL.Scheme, r.URL.Host = "http", target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
	health := func() store.AppHealth { h, _ := e.store.GetAppHealth(ctx, pid, store.EnvProd); return h }
	list := func() string { return a.get("/projects").Body.String() }

	e.srv.checkApps(ctx)
	if h := health(); h.State != store.HealthUp || len(h.Online) == 0 {
		t.Fatalf("health: %+v", h)
	}
	if b := list(); !strings.Contains(b, `href="https://shop.example.com`) || !strings.Contains(b, ">online<") {
		t.Error("an app that answers has no URL on the list")
	}
	status.Store(502)
	e.srv.checkApps(ctx)
	if h := health(); h.State != store.HealthUp || h.Failures != 1 {
		t.Fatalf("one failure: %+v", h)
	}
	e.srv.checkApps(ctx)
	if h := health(); h.State != store.HealthDown {
		t.Fatalf("two failures: %+v", h)
	}
	if b := list(); strings.Contains(b, `href="https://shop.example.com`) || !strings.Contains(b, "Production is down") || !strings.Contains(b, "Troubleshoot prod") {
		t.Errorf("the list does not alert, or still shows the URL: %s", b)
	}
	// The buttons keep their slots (issue #198): Redeploy, Turn on/off, then
	// Troubleshoot, after the environment's fixed-width name.
	if b := list(); !inOrder(b, `<span class="env-tag muted small">prod</span>`, `title="Redeploy prod"`, `title="Turn prod off"`, `title="Troubleshoot prod"`) {
		t.Errorf("the prod buttons are out of their slots: %s", b)
	}
	status.Store(200)
	e.srv.checkApps(ctx)
	if h := health(); h.State != store.HealthUp || h.Failures != 0 {
		t.Fatalf("recovered: %+v", h)
	}
	logs := a.get("/projects/" + itoa(pid) + "/logs").Body.String()
	if !strings.Contains(logs, "app.down") || !strings.Contains(logs, "app.up") {
		t.Error("going down and coming back are not logged")
	}

	// A result that has grown old is not shown.
	h := health()
	h.CheckedAt = time.Now().Add(-time.Hour)
	if _, err := e.store.SaveAppHealth(ctx, h); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(list(), `href="https://shop.example.com`) {
		t.Error("an old check still shows the URL")
	}
	// A check that ends after the app was turned off is dropped.
	if err := e.store.SetEnvOff(ctx, pid, store.EnvProd, true); err != nil {
		t.Fatal(err)
	}
	if saved, err := e.store.SaveAppHealth(ctx, h); saved || err != nil {
		t.Fatalf("saved a check of a turned off app: %v, %v", saved, err)
	}
}

// TestApprovalsPage checks that every query runs, and that a paused run is
// listed with its link.
func TestApprovalsPage(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if b := a.get("/approvals").Body.String(); !strings.Contains(b, "Nothing is waiting for you") {
		t.Fatal("empty page")
	}
	_, wf := setupWorkflow(t, e, a, "full-delivery")
	e.startEngine()
	id := runIDFromLocation(t, a.post("/workflows/"+itoa(wf.ID)+"/runs", nil).Header().Get("Location"))
	e.waitRun(id, "awaiting_approval")
	pid := wf.ProjectID
	dep, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "abc", Env: store.EnvProd, Trigger: store.TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishDeployment(ctx, dep, store.DeployBlocked, "", "blocked"); err != nil {
		t.Fatal(err)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	n, err := e.store.CreateNode(ctx, store.NodeSettings{Name: "waiting", Role: store.NodeDev, Docker: true}, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.EnrollNode(ctx, store.Enrollment{Token: "tok", PublicKey: nodeproto.EncodePublicKey(pub), Hostname: "waiting", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	node := n.ID
	body := a.get("/approvals").Body.String()
	for _, want := range []string{`href="/runs/` + itoa(id) + `"`, `href="/deployments/` + itoa(dep) + `"`, `href="/nodes/` + itoa(node) + `"`} {
		if !strings.Contains(body, want) {
			t.Errorf("%s not listed", want)
		}
	}
	if b := a.get("/approvals?project_id=" + itoa(pid)).Body.String(); strings.Contains(b, `href="/nodes/`+itoa(node)+`"`) {
		t.Error("a project's list holds a node")
	}
	if b := a.get("/projects").Body.String(); !strings.Contains(b, "2 approvals needed") {
		t.Error("the Projects list does not count the approvals")
	}
	// A newer deployment settles the blocked one.
	if _, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "def", Env: store.EnvProd, Trigger: store.TriggerManual}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.get("/approvals").Body.String(), "Deployment #"+itoa(dep)) {
		t.Error("a superseded blocked deployment is still listed")
	}
}

// inOrder reports whether every part occurs in s, each after the one before.
func inOrder(s string, parts ...string) bool {
	for _, p := range parts {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}
