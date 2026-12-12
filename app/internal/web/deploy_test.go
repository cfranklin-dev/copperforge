package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// webNodes is a fake deploy.NodeRunner: nodes are always connected, app
// execs are recorded, the deploy script "runs" (optionally blocking until
// released or canceled) and the release marker is the deployed commit.
type webNodes struct {
	s         *Server
	mu        sync.Mutex
	execs     []nodeproto.AppExec
	release   map[int64]string // node -> deployed commit
	block     chan struct{}
	firewalls int
}

func (w *webNodes) Node(ctx context.Context, id int64) (store.Node, bool, error) {
	n, err := w.s.store.GetNode(ctx, id)
	return n, err == nil, err
}

func (w *webNodes) Firewall(context.Context, int64, io.Writer) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.firewalls++
	return nil
}

func (w *webNodes) OfferRelease(dep, node int64, data []byte) (nodeproto.Release, func()) {
	return deployNodes{w.s}.OfferRelease(dep, node, data)
}

func (w *webNodes) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	if err := req.Validate(); err != nil {
		return nodeproto.AppExecDone{}, err
	}
	w.mu.Lock()
	w.execs = append(w.execs, req)
	if w.release == nil {
		w.release = map[int64]string{}
	}
	block := w.block
	marker := w.release[nodeID]
	w.mu.Unlock()
	if strings.HasPrefix(req.Script, "cat ") {
		_, _ = io.WriteString(out, marker+"\n")
		return nodeproto.AppExecDone{ID: req.ID, Output: marker + "\n"}, nil
	}
	if req.Release != nil {
		for _, v := range req.Env {
			if c, ok := strings.CutPrefix(v, "COPPERFORGE_COMMIT="); ok {
				w.mu.Lock()
				w.release[nodeID] = c
				w.mu.Unlock()
			}
		}
		if block != nil {
			select {
			case <-block:
			case <-ctx.Done():
				return nodeproto.AppExecDone{}, ctx.Err()
			}
		}
		_, _ = io.WriteString(out, "Container app started\n")
	}
	return nodeproto.AppExecDone{ID: req.ID}, nil
}

func (w *webNodes) all() []nodeproto.AppExec {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]nodeproto.AppExec(nil), w.execs...)
}

func (e *testEnv) waitDeployment(id int64) store.Deployment {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		d, err := e.store.GetDeployment(context.Background(), id)
		if err != nil {
			e.t.Fatal(err)
		}
		if !d.Active() {
			return d
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("deployment %d still %s", id, d.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// approvedNode adds an approved node with Docker on; it returns its ID and
// private key.
func approvedNode(t *testing.T, e *testEnv, name, role string) (int64, ed25519.PrivateKey) {
	t.Helper()
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	n, err := e.store.CreateNode(ctx, store.NodeSettings{Name: name, Role: role, Docker: true, Firewall: true}, "tok-"+name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.EnrollNode(ctx, store.Enrollment{Token: "tok-" + name, PublicKey: nodeproto.EncodePublicKey(pub), Hostname: name, Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ApproveNode(ctx, n.ID, nodeproto.EncodePublicKey(pub)); err != nil {
		t.Fatal(err)
	}
	return n.ID, priv
}

// deployProject creates a local project with one commit on main, a prod
// node, and turns deployments on (globally and for the project).
func deployProject(t *testing.T, e *testEnv, a *authed) (int64, *webNodes) {
	t.Helper()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "compose.yaml", "services: {}\n")
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	prod, _ := approvedNode(t, e, "prod-1", store.NodeProd)
	rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(prod)}, "deploy_dir": {"shop"}, "block_on": {"medium"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save settings: %d %s", rec.Code, rec.Body)
	}
	w := &webNodes{s: e.srv}
	e.srv.deployer.Nodes = w
	e.srv.deployer.Poll = time.Millisecond
	return pid, w
}

// commitToMain commits a file on a run branch and merges it into main
// (without the web's after-merge hooks).
func commitToMain(t *testing.T, e *testEnv, pid int64, branch, path, content string) {
	t.Helper()
	ctx := context.Background()
	m := e.srv.repos.Manager()
	p := gitrepo.Project{ID: pid, Name: "Shop", DefaultBranch: "main"}
	base, err := m.Resolve(ctx, p, branch, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CommitChanges(ctx, p, branch, base.Commit, []gitrepo.Change{{Path: path, Content: []byte(content)}}, "add "+path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, p, branch, ""); err != nil {
		t.Fatal(err)
	}
}

func reviewReply(text string) func(context.Context, llm.Request) (llm.Result, error) {
	return func(context.Context, llm.Request) (llm.Result, error) {
		return llm.Result{StopReason: "end_turn", Text: text, ServedModel: deploy.ReviewModel, InputTokens: 2000, OutputTokens: 100}, nil
	}
}

func deploymentIDFrom(loc string) int64 {
	id, _ := strconv.ParseInt(strings.TrimPrefix(loc, "/deployments/"), 10, 64)
	return id
}

// TestDeploySettings covers the Deploy tab's settings on nodes (issues
// #111, #126): off by default, node pickers (only approved nodes with
// Docker), the two node types, validation, the store's node checks shown
// as field errors, the SSH/cloud actions gone, and the global switch.
func TestDeploySettings(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "My Shop", DefaultBranch: "main"})
	prod, _ := approvedNode(t, e, "prod-1", store.NodeProd)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	_, _ = e.store.CreateNode(ctx, store.NodeSettings{Name: "fresh", Role: store.NodeProd, Docker: true}, "tok-fresh")
	tab := "/projects/" + itoa(pid) + "/deploy"
	body := a.get(tab).Body.String()
	for _, want := range []string{"Environments", "deployments off", "off for this instance", `value="my-shop"`,
		`name="prod_node"`, `name="dev_node"`, ">prod-1</option>", ">dev-1</option>", "fresh (not approved yet)", "Block on medium, high or critical findings (default)", "Claude Fable 5.2"} {
		if !strings.Contains(body, want) {
			t.Errorf("tab lacks %q", want)
		}
	}
	// Promote lives on the Branches tab (issue #139).
	if strings.Contains(body, "Promote main to prod") {
		t.Error("deploy tab still has Promote")
	}
	if br := a.get("/projects/" + itoa(pid) + "/branches").Body.String(); !strings.Contains(br, `id="branches-devprod"`) || !strings.Contains(br, "Promote main to prod") {
		t.Error("branches tab lacks Dev and prod with Promote")
	}
	for _, gone := range []string{`id="dp-host"`, `id="dp-token"`, "Create server", `id="dp-cmd"`, `value="custom"`, `value="static"`, "deploy-public-key"} {
		if strings.Contains(body, gone) {
			t.Errorf("tab still has %q", gone)
		}
	}
	if !strings.Contains(a.get("/settings").Body.String(), `action="/settings/deployments"`) {
		t.Fatal("settings lack the deployments switch")
	}
	bad := url.Values{"enabled": {"on"}, "prod_branch": {"main"}, "deploy_dir": {"../etc"},
		"block_on": {"sometimes"}, "health_url": {"ftp://x"}}
	rec := a.post(tab, bad)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid save: %d", rec.Code)
	}
	for _, want := range []string{"must differ from the dev", "lowercase letters", "Choose a blocking policy", "health check must be",
		"Pick the node to deploy to"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("errors lack %q", want)
		}
	}
	// A dev node picked as prod: the store refuses it.
	rec = a.post(tab, url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "prod_node": {itoa(dev)}, "block_on": {"medium"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "is a dev node; pick a prod node") {
		t.Fatalf("role mismatch: %d", rec.Code)
	}
	good := url.Values{"enabled": {"on"}, "prod_branch": {"release"}, "prod_node": {itoa(prod)},
		"dev_node": {itoa(dev)}, "deploy_dir": {"my-shop"}, "block_on": {"critical"}}
	if rec := a.post(tab, good); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	// The containers and ports come from the template (issue #143).
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployContainer, 3000, 8081, 0, false, 0))
	c, _ := e.store.GetDeployConfig(ctx, pid)
	if !c.Enabled || c.ProdBranch != "release" || c.BlockOn != "critical" || c.KeySet || c.DeployDir != "" || c.StaticPort != 8081 ||
		c.ProdNodeID != prod || c.DevNodeID != dev || c.Target != store.TargetNode || c.AppPort != 3000 {
		t.Fatalf("saved: %+v", c)
	}
	body = a.get(tab).Body.String()
	if !strings.Contains(body, "prod <code>prod-1</code>") || !strings.Contains(body, "dev <code>dev-1</code>") {
		t.Fatal("tab lacks the nodes")
	}
	// Another project may not take the same port on the node.
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Blog", DefaultBranch: "main"})
	if _, err := e.store.SaveContainerTemplate(ctx, other, compose.FromLegacy(store.DeployStaticDocker, 0, 8081, 0, false, 0)); err != nil {
		t.Fatal(err)
	}
	rec = a.post("/projects/"+itoa(other)+"/deploy", url.Values{"prod_branch": {"prod"}, "prod_node": {itoa(prod)}, "block_on": {"medium"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "already uses port 8081 on node prod-1") || !strings.Contains(rec.Body.String(), "Docker tab") {
		t.Fatalf("port clash: %d", rec.Code)
	}
	// The node lists the project; its setup opens the project's port.
	if page := a.get("/nodes/" + itoa(prod)).Body.String(); !strings.Contains(page, "~/apps/my-shop") {
		t.Fatal("node page lacks the project")
	}
	n, _ := e.store.GetNode(ctx, prod)
	if cfg := e.srv.nodeSetupConfig(ctx, n); len(cfg.ExtraPorts) != 1 || cfg.ExtraPorts[0].Port != 8081 {
		t.Fatalf("firewall ports %+v", cfg.ExtraPorts)
	}
	for _, gone := range []string{"/key", "/forget-host-key", "/server", "/forget-server"} {
		if rec := a.post(tab+gone, url.Values{"confirm": {"yes"}}); rec.Code != http.StatusGone {
			t.Errorf("%s: %d", gone, rec.Code)
		}
	}
	// A project still on SSH is told to pick a node.
	legacy, _ := e.store.CreateProject(ctx, store.Project{Name: "Old", DefaultBranch: "main"})
	lc, _ := e.store.GetDeployConfig(ctx, legacy)
	lc.Target, lc.Host = store.TargetSSH, "203.0.113.5"
	_ = e.store.SaveDeployConfig(ctx, lc)
	if body := a.get("/projects/" + itoa(legacy) + "/deploy").Body.String(); !strings.Contains(body, "Old SSH/cloud settings are no longer used") {
		t.Fatal("no legacy notice")
	}
}

// TestPromoteAndDeploy covers promoting dev to prod (confirmed only), the
// promotion with deployments off (nothing deployed), and with them on: the
// redirect to the live deployment, review, the node exec, verification,
// history, the deployment page, the Cost tab and the webhook loop guard.
func TestPromoteAndDeploy(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	tab := "/projects/" + itoa(pid) + "/deploy"
	e.fake.Respond = reviewReply(`{"summary":"Looks sound.","findings":[{"severity":"low","title":"Add rate limiting","location":"api.go","detail":"d"}]}`)

	if rec := a.post(tab+"/promote", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed promote: %d", rec.Code)
	}
	if e.srv.isProdPush(ctx, pid, []byte(`{"ref":"refs/heads/prod"}`)) {
		t.Fatal("prod push skipped before any promotion")
	}
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "false")
	rec := a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	if f := flashOf(rec); !strings.HasPrefix(f, "ok|Promoted main to prod") || !strings.Contains(f, "nothing was deployed") {
		t.Fatalf("promote with deployments off: %q", f)
	}
	if list, _ := e.store.ListDeployments(ctx, pid, 5); len(list) != 0 {
		t.Fatal("deployed while off")
	}
	tip, _ := e.srv.repos.ProdStatus(ctx, pid, "prod")
	if tip.ProdTip == "" || tip.Ahead != 0 {
		t.Fatalf("prod: %+v", tip)
	}
	if f := flashOf(a.post(tab+"/promote", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "already has every commit") {
		t.Fatalf("second promote: %q", f)
	}

	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	rec = a.post(tab+"/run", url.Values{"confirm": {"yes"}})
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "/deployments/") {
		t.Fatalf("deploy prod: %d %s %q", rec.Code, loc, flashOf(rec))
	}
	id := deploymentIDFrom(loc)
	d := e.waitDeployment(id)
	if d.Status != store.DeploySucceeded || d.Commit != tip.ProdTip || d.Trigger != store.TriggerManual || d.ReviewStatus != store.ReviewPassed ||
		d.Input != 2000 || d.Env != store.EnvProd || d.Host != "prod-1" {
		t.Fatalf("deployment: %+v", d)
	}
	execs := nodes.all()
	if len(execs) != 2 || execs[0].Script != deploy.NodeComposeCommand || execs[0].Dir != "shop" || execs[0].Release == nil ||
		!strings.Contains(strings.Join(execs[0].Env, " "), "COPPERFORGE_COMMIT="+tip.ProdTip) || nodes.firewalls != 1 {
		t.Fatalf("execs: %+v firewalls %d", execs, nodes.firewalls)
	}
	req := e.fake.Calls()[len(e.fake.Calls())-1]
	// Always Fable: no refusal fallbacks even though they are on globally.
	if req.Model.ID != "claude-fable-5-2" || req.Fallbacks || !e.srv.fallbacksEnabled(ctx) || !strings.Contains(req.Prompt, "compose.yaml") ||
		!strings.Contains(req.System, "<deployment>") || !strings.Contains(req.System, "Prod: branch prod on node prod-1") || !strings.Contains(req.System, "## D. Deploying to Copperforge nodes") {
		t.Fatalf("review request: %s %.200s", req.Model.ID, req.Prompt)
	}
	page := a.get(loc).Body.String()
	for _, want := range []string{"Deployment #", "succeeded", "Looks sound.", "Add rate limiting", "Container app started", "Release marker matches", "prod node prod-1"} {
		if !strings.Contains(page, want) {
			t.Errorf("deployment page lacks %q", want)
		}
	}
	if strings.Contains(page, `sse-connect`) {
		t.Error("a finished deployment still streams")
	}
	body := a.get(tab).Body.String()
	if !strings.Contains(body, "deploys on promote") || !strings.Contains(body, `href="/deployments/`+itoa(id)+`"`) || !strings.Contains(body, "Redeploy") {
		t.Fatal("tab lacks the history or the redeploy button")
	}
	// What production runs is an environment row, not a branch row (issues #139, #140).
	if strings.Contains(body, "<td>production</td>") || !strings.Contains(body, `by <a href="/deployments/`+itoa(id)+`">deployment #`+itoa(id)+`</a>`) {
		t.Error("environments card does not show the prod deployment, or the production row is back")
	}
	if cost := a.get("/projects/" + itoa(pid) + "/cost").Body.String(); !strings.Contains(cost, "deployment reviews") {
		t.Fatal("cost tab lacks the review")
	}

	// A new dev commit: promotion deploys it (the review runs again).
	commitToMain(t, e, pid, "agentflow/run-2", "app.go", "package app\n")
	calls := len(e.fake.Calls())
	rec = a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	if !strings.HasPrefix(rec.Header().Get("Location"), "/deployments/") || !strings.Contains(flashOf(rec), "Deploying it now") {
		t.Fatalf("promote: %q %q", rec.Header().Get("Location"), flashOf(rec))
	}
	list, _ := e.store.ListDeployments(ctx, pid, 5)
	d = e.waitDeployment(list[0].ID)
	if d.Status != store.DeploySucceeded || d.Trigger != store.TriggerPromote || len(e.fake.Calls()) != calls+1 {
		t.Fatalf("promote deployment: %+v", d)
	}

	// Pushes of the prod branch never start workflow runs.
	wf, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "On push"}, nil)
	_ = e.store.SetWebhookEnabled(ctx, wf, true)
	w, _ := e.store.GetWorkflow(ctx, wf)
	hreq, _ := http.NewRequest(http.MethodPost, "/hooks/workflows/"+itoa(wf), strings.NewReader(`{"ref":"refs/heads/prod","commits":[{"id":"abc","message":"m"}]}`))
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("X-AgentFlow-Token", w.WebhookToken)
	if hrec := e.do(hreq); !strings.Contains(hrec.Body.String(), "prod branch does not trigger runs") {
		t.Fatalf("webhook: %d %s", hrec.Code, hrec.Body)
	}
}

// TestDeploymentBlockedAndOverride covers a review that blocks (nothing
// reaches the node), "Deploy anyway" (confirmed only), cancel, and the
// live stream.
func TestDeploymentBlockedAndOverride(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	e.fake.Respond = reviewReply(`{"summary":"Unsafe.","findings":[{"severity":"critical","title":"Hard-coded password","location":"compose.yaml:3","detail":"d"}]}`)
	rec := a.post("/projects/"+itoa(pid)+"/deploy/promote", url.Values{"confirm": {"yes"}})
	if !strings.HasPrefix(rec.Header().Get("Location"), "/deployments/") {
		t.Fatalf("promote: %q", flashOf(rec))
	}
	list, _ := e.store.ListDeployments(ctx, pid, 5)
	d := e.waitDeployment(list[0].ID)
	if d.Status != store.DeployBlocked || len(nodes.all()) != 0 {
		t.Fatalf("blocked: %+v %v", d, nodes.all())
	}
	page := a.get("/deployments/" + itoa(d.ID)).Body.String()
	if !strings.Contains(page, "Deploy anyway") || !strings.Contains(page, "Hard-coded password") || !strings.Contains(page, "critical") {
		t.Fatal("blocked page")
	}
	if rec := a.post("/deployments/"+itoa(d.ID)+"/override", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed override: %d", rec.Code)
	}
	rec = a.post("/deployments/"+itoa(d.ID)+"/override", url.Values{"confirm": {"yes"}})
	list, _ = e.store.ListDeployments(ctx, pid, 5)
	if list[0].ID == d.ID || rec.Header().Get("Location") != "/deployments/"+itoa(list[0].ID) {
		t.Fatalf("override: %q", flashOf(rec))
	}
	o := e.waitDeployment(list[0].ID)
	if o.Status != store.DeploySucceeded || o.ReviewStatus != store.ReviewIgnored || o.Trigger != store.TriggerOverride || len(e.fake.Calls()) != 1 {
		t.Fatalf("override deployment: %+v", o)
	}
	if rec := a.post("/deployments/"+itoa(o.ID)+"/override", url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "Only a blocked deployment") {
		t.Fatalf("override of a success: %q", flashOf(rec))
	}

	// Cancel a deployment stuck on the node. The commit's review is reused
	// and judged by the current policy, so relax it.
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.BlockOn = store.BlockNone
	_ = e.store.SaveDeployConfig(ctx, cfg)
	nodes.mu.Lock()
	nodes.block = make(chan struct{})
	before := len(nodes.execs)
	nodes.mu.Unlock()
	rec = a.post("/projects/"+itoa(pid)+"/deploy/run", url.Values{"confirm": {"yes"}})
	loc := rec.Header().Get("Location")
	id := deploymentIDFrom(loc)
	if id == 0 {
		t.Fatalf("deploy: %q %q", loc, flashOf(rec))
	}
	if rec := a.post("/projects/"+itoa(pid)+"/deploy/run", url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "already running") {
		t.Fatalf("second deploy: %q", flashOf(rec))
	}
	if body := a.get(loc).Body.String(); !strings.Contains(body, `sse-connect="/deployments/`+itoa(id)+`/events"`) {
		t.Fatal("active deployment page does not stream")
	}
	deadline := time.Now().Add(30 * time.Second)
	for len(nodes.all()) == before {
		if time.Now().After(deadline) {
			t.Fatal("the deploy exec never started")
		}
		time.Sleep(5 * time.Millisecond)
	}
	sctx, scancel := context.WithTimeout(ctx, 300*time.Millisecond)
	sreq := httptest.NewRequest(http.MethodGet, loc+"/events", nil).WithContext(sctx)
	sreq.AddCookie(a.cookie)
	srec := e.do(sreq)
	scancel()
	if !strings.Contains(srec.Body.String(), "event: snap-1") || !strings.Contains(srec.Body.String(), "unpacks and starts it as coppersmith") {
		t.Fatalf("live stream: %s", srec.Body)
	}
	if rec := a.post(loc+"/cancel", nil); !strings.HasPrefix(flashOf(rec), "ok|Deployment canceled") {
		t.Fatalf("cancel: %q", flashOf(rec))
	}
	if c := e.waitDeployment(id); c.Status != store.DeployCanceled {
		t.Fatalf("canceled: %+v", c)
	}
	if body := a.get(loc + "/events").Body.String(); !strings.Contains(body, "event: done") {
		t.Fatalf("finished stream: %s", body)
	}

	// Once prod moved on, the old blocked commit cannot be deployed anyway.
	commitToMain(t, e, pid, "agentflow/run-2", "fix.txt", "fixed\n")
	if _, err := e.srv.repos.Promote(ctx, pid, "prod"); err != nil {
		t.Fatal(err)
	}
	if rec := a.post("/deployments/"+itoa(d.ID)+"/override", url.Values{"confirm": {"yes"}}); !strings.Contains(flashOf(rec), "no longer its tip") {
		t.Fatalf("override of an old commit: %q", flashOf(rec))
	}
}

// TestDevDeploys covers dev deployments (issue #126): "Deploy to dev"
// (confirmed, not reviewed), a merge an administrator made (not reviewed),
// one an unattended run made (reviewed), and a dev deploy that waits for
// the running deployment instead of being dropped.
func TestDevDeploys(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	tab := "/projects/" + itoa(pid) + "/deploy"
	e.fake.Respond = reviewReply(`{"summary":"Sound.","findings":[]}`)
	if f := flashOf(a.post(tab+"/dev", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "Pick a dev node") {
		t.Fatalf("no dev node: %q", f)
	}
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID = dev
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if body := a.get(tab).Body.String(); !strings.Contains(body, ">Deploy to dev</button>") || !strings.Contains(body, "behind main") {
		t.Fatal("tab lacks Deploy to dev")
	}
	if rec := a.post(tab+"/dev", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	rec := a.post(tab+"/dev", url.Values{"confirm": {"yes"}})
	d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location")))
	if d.Status != store.DeploySucceeded || d.Env != store.EnvDev || d.Trigger != store.TriggerDev || d.ReviewStatus != store.ReviewSkipped ||
		d.NodeID != dev || d.Branch != "main" || len(e.fake.Calls()) != 0 {
		t.Fatalf("dev deploy: %+v", d)
	}
	if ex := nodes.all(); len(ex) != 2 || nodes.firewalls != 1 {
		t.Fatalf("execs %d firewalls %d", len(ex), nodes.firewalls)
	}

	// A merge an administrator made (an actor in the context): no review.
	commitToMain(t, e, pid, "agentflow/run-2", "a.txt", "a\n")
	actx := store.WithActor(ctx, store.Actor{Name: store.BuiltinAdminName})
	if note := e.srv.devAfterMerge(actx, pid); !strings.Contains(note, "dev node") {
		t.Fatalf("note %q", note)
	}
	list, _ := e.store.ListDeployments(ctx, pid, 1)
	d = e.waitDeployment(list[0].ID)
	if d.Trigger != store.TriggerDev || d.Status != store.DeploySucceeded || len(e.fake.Calls()) != 0 {
		t.Fatalf("attended merge: %+v", d)
	}
	// One an unattended run made: reviewed.
	commitToMain(t, e, pid, "agentflow/run-3", "b.txt", "b\n")
	_ = e.srv.devAfterMerge(ctx, pid)
	list, _ = e.store.ListDeployments(ctx, pid, 1)
	d = e.waitDeployment(list[0].ID)
	if d.Trigger != store.TriggerDevMerged || d.ReviewStatus != store.ReviewPassed || len(e.fake.Calls()) != 1 {
		t.Fatalf("unattended merge: %+v", d)
	}

	// While a deployment runs, the dev deploy waits and then starts.
	nodes.mu.Lock()
	nodes.block = make(chan struct{})
	nodes.mu.Unlock()
	rec = a.post(tab+"/run", url.Values{"confirm": {"yes"}})
	_ = a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	running, _ := e.store.ListDeployments(ctx, pid, 1)
	commitToMain(t, e, pid, "agentflow/run-4", "c.txt", "c\n")
	if note := e.srv.devAfterMerge(ctx, pid); !strings.Contains(note, "starts when the running deployment ends") {
		t.Fatalf("waiting note %q", note)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); !c.DevWanted || !c.DevReview {
		t.Fatal("dev deploy not remembered")
	}
	nodes.mu.Lock()
	close(nodes.block)
	nodes.block = nil
	nodes.mu.Unlock()
	e.waitDeployment(running[0].ID)
	deadline := time.Now().Add(30 * time.Second)
	for {
		list, _ = e.store.ListDeployments(ctx, pid, 1)
		if list[0].ID != running[0].ID && list[0].Env == store.EnvDev {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiting dev deploy never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if d := e.waitDeployment(list[0].ID); d.Trigger != store.TriggerDevMerged || d.Status != store.DeploySucceeded {
		t.Fatalf("waited dev deploy: %+v", d)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); c.DevWanted {
		t.Fatal("wanted flag not cleared")
	}
	// Chats about the project carry its deployment too (issue #126).
	sys, err := e.srv.chatSystemPrompt(ctx, store.Chat{ProjectID: pid, Model: "claude-opus-5-5"}, nil)
	if err != nil || !strings.Contains(sys, "<deployment>") || !strings.Contains(sys, "Dev: branch main on node dev-1") || !strings.Contains(sys, "## D. Deploying") {
		t.Fatalf("chat prompt: %v %.300s", err, sys)
	}
	_ = rec
}

// TestAgentArchive covers the release download (issue #126): only the
// deployment's node, with a fresh signature, while it is offered, a few
// times at most.
func TestAgentArchive(t *testing.T) {
	e := newTestEnv(t, withPassword)
	node, priv := approvedNode(t, e, "prod-1", store.NodeProd)
	other, otherPriv := approvedNode(t, e, "prod-2", store.NodeProd)
	rel, release := deployNodes{e.srv}.OfferRelease(42, node, []byte("ARCHIVE"))
	if rel.Size != 7 || len(rel.SHA256) != 64 {
		t.Fatalf("release %+v", rel)
	}
	get := func(nodeID int64, key ed25519.PrivateKey, dep int64, ts time.Time) *httptestRecorder {
		req := httptest.NewRequest(http.MethodGet, "/agent/deployments/"+itoa(dep)+"/archive", nil)
		req.Header.Set(nodeproto.HeaderNode, itoa(nodeID))
		req.Header.Set(nodeproto.HeaderTime, strconv.FormatInt(ts.Unix(), 10))
		req.Header.Set(nodeproto.HeaderSig, nodeproto.Sign(key, nodeproto.ArchiveMessage(nodeID, dep, ts.Unix())))
		return e.do(req)
	}
	if rec := get(node, priv, 42, time.Now()); rec.Code != http.StatusOK || rec.Body.String() != "ARCHIVE" {
		t.Fatalf("download: %d %q", rec.Code, rec.Body)
	}
	if rec := get(other, otherPriv, 42, time.Now()); rec.Code != http.StatusNotFound {
		t.Fatalf("another node: %d", rec.Code)
	}
	if rec := get(node, otherPriv, 42, time.Now()); rec.Code != http.StatusForbidden {
		t.Fatalf("wrong key: %d", rec.Code)
	}
	if rec := get(node, priv, 42, time.Now().Add(-time.Hour)); rec.Code != http.StatusForbidden {
		t.Fatalf("stale signature: %d", rec.Code)
	}
	_ = get(node, priv, 42, time.Now())
	_ = get(node, priv, 42, time.Now())
	if rec := get(node, priv, 42, time.Now()); rec.Code != http.StatusNotFound {
		t.Fatalf("a fourth download: %d", rec.Code)
	}
	release()
	rel, release = deployNodes{e.srv}.OfferRelease(43, node, []byte("X"))
	release()
	if rec := get(node, priv, 43, time.Now()); rec.Code != http.StatusNotFound {
		t.Fatalf("after release: %d", rec.Code)
	}
}

// TestDeploymentTroubleshoot covers "Troubleshoot with Claude" (issue
// #114) on a node: the button on an ended deployment, confirmation, the
// background session whose diagnostics run as app execs on the node, the
// report rendered as escaped Markdown with the diagnostics below, and the
// polled section.
func TestDeploymentTroubleshoot(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	e.fake.Respond = reviewReply(`{"summary":"Sound.","findings":[]}`)
	tab := "/projects/" + itoa(pid) + "/deploy"
	_ = a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	list, _ := e.store.ListDeployments(ctx, pid, 1)
	if len(list) != 1 {
		t.Fatal("no deployment")
	}
	d := e.waitDeployment(list[0].ID)
	page := "/deployments/" + itoa(d.ID)
	if body := a.get(page).Body.String(); !strings.Contains(body, `id="deploy-troubleshoot"`) || !strings.Contains(body, "Troubleshoot with Claude") {
		t.Fatalf("page lacks the troubleshoot button")
	}
	if rec := a.post(page+"/troubleshoot", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	release := make(chan struct{})
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.Model.ID != deploy.TroubleshootModel || len(req.Tools) != 1 {
			t.Errorf("request: %s %d tools", req.Model.ID, len(req.Tools))
		}
		req.RunTool(ctx, llm.ToolCall{Name: "run_diagnostic", Input: []byte(`{"check":"compose_status"}`)})
		<-release
		return llm.Result{StopReason: "end_turn", FinalText: "## Summary\nThe app is up. <script>x</script>", ServedModel: deploy.TroubleshootModel, InputTokens: 900, OutputTokens: 80}, nil
	}
	rec := a.post(page+"/troubleshoot", url.Values{"confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != page+"#deploy-troubleshoot" {
		t.Fatalf("start: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	waitFor := func(cond func(store.Troubleshoot) bool) store.Troubleshoot {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			tr, err := e.store.LatestTroubleshoot(ctx, d.ID)
			if err == nil && cond(tr) {
				return tr
			}
			if time.Now().After(deadline) {
				t.Fatalf("troubleshoot: %+v %v", tr, err)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(func(tr store.Troubleshoot) bool { return strings.Contains(tr.Log, "compose_status") })
	if f := flashOf(a.post(page+"/troubleshoot", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "already troubleshooting") {
		t.Errorf("second start: %q", f)
	}
	close(release)
	tr := waitFor(func(tr store.Troubleshoot) bool { return !tr.Running() })
	if tr.Status != store.TroubleshootSucceeded || tr.Input != 900 {
		t.Fatalf("session: %+v", tr)
	}
	body := a.get(page).Body.String()
	for _, want := range []string{"<h3>Summary</h3>", "The app is up.", "&lt;script&gt;", "Diagnostics Claude ran", "$ compose_status", "Troubleshoot again"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	execs := nodes.all()
	last := execs[len(execs)-1]
	if last.Script != "docker compose -p 'cf_shop' ps -a" || last.Release != nil {
		t.Errorf("diagnostic exec: %+v", last)
	}
	if body := a.get("/projects/" + itoa(pid) + "/cost").Body.String(); !strings.Contains(body, "deployment reviews and troubleshooting") {
		t.Errorf("cost tab lacks troubleshooting")
	}
}

// TestDeployAutofill covers "Autofill with Claude" for the deployment
// settings (issue #115) on nodes: confirmation, the background suggestion
// refilling only the repository-dependent fields (never the nodes, prod
// branch, policy or the switch), types nodes cannot run left out with a
// note, a suggested Docker type becoming a container template proposal
// (issue #143), nothing saved, field errors like Save, and failures
// keeping the form.
func TestDeployAutofill(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	tab := "/projects/" + itoa(pid) + "/deploy"
	before, _ := e.store.GetDeployConfig(ctx, pid)
	body := a.get(tab).Body.String()
	if !strings.Contains(body, `hx-post="`+tab+`/autofill"`) || !strings.Contains(body, `hx-include="#deploy-form"`) {
		t.Fatalf("tab lacks the autofill button")
	}
	form := url.Values{"enabled": {"on"}, "prod_branch": {"release"}, "prod_node": {itoa(before.ProdNodeID)},
		"deploy_dir": {"shop"}, "block_on": {"high"}}
	if rec := a.post(tab+"/autofill", form); rec.Code != http.StatusBadRequest || len(e.fake.Calls()) != 0 {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	form.Set("confirm", "yes")
	reply := "<deploy_type>custom</deploy_type><deploy_dir>webshop</deploy_dir>\n<deploy_command>\nrm -rf /\n</deploy_command>\n<static_port>8081</static_port>\n" +
		"<health_url>https://shop.example.com/healthz</health_url>\n<region>fra1</region>\n<block_on>none</block_on>\n<notes>Based on compose.yaml.</notes>"
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if !strings.Contains(req.Prompt, "compose.yaml") || !strings.Contains(req.Prompt, "nodes (prod and dev)") || strings.Contains(req.System, "over SSH") {
			t.Errorf("request: %.300s", req.Prompt)
		}
		return llm.Result{StopReason: "end_turn", Text: reply}, nil
	}
	body = autofillResult(t, a, tab, form).Body.String()
	for _, want := range []string{"Suggested by Claude Sonnet 5.5, not saved yet", "Based on compose.yaml.", "which nodes cannot run", `value="webshop"`,
		`value="https://shop.example.com/healthz"`, `value="release"`, `<option value="high" selected>`, `id="deploy-settings" open`} {
		if !strings.Contains(body, want) {
			t.Errorf("refilled tab lacks %q", want)
		}
	}
	if strings.Contains(body, "rm -rf") || strings.Contains(body, "fra1") {
		t.Error("a command or cloud option was taken")
	}
	if after, _ := e.store.GetDeployConfig(ctx, pid); !reflect.DeepEqual(after, before) {
		t.Errorf("autofill saved settings:\n%+v\n%+v", before, after)
	}
	if body := a.get(tab).Body.String(); strings.Contains(body, "not saved yet") {
		t.Error("autofill shown twice")
	}
	if ps, _ := e.store.ListTemplateProposals(ctx, pid, 10); len(ps) != 0 {
		t.Fatalf("a proposal for a type nodes cannot run: %+v", ps)
	}
	// The container type and app port become a proposal; a bad directory
	// shows Save's field error.
	e.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) {
		return llm.Result{StopReason: "end_turn", Text: "<deploy_type>container</deploy_type><app_port>3000</app_port><deploy_dir>Bad Dir</deploy_dir><deploy_command>default</deploy_command>"}, nil
	}
	body = autofillResult(t, a, tab, form).Body.String()
	if !strings.Contains(body, "see proposal #1 on the Docker tab") || !strings.Contains(body, `class="field-error"`) {
		t.Errorf("type refill: %s", body)
	}
	ps, _ := e.store.ListTemplateProposals(ctx, pid, 10)
	if len(ps) != 1 || ps[0].Status != store.ProposalPending || ps[0].Source != store.ProposalFromAutofill || len(ps[0].Spec.Services) != 1 ||
		ps[0].Spec.Services[0].Source != compose.SourceBuild || ps[0].Spec.Services[0].Ports[0].Container != 3000 {
		t.Fatalf("proposal: %+v", ps)
	}
	if after, _ := e.store.GetDeployConfig(ctx, pid); !reflect.DeepEqual(after, before) {
		t.Errorf("the proposal changed the settings")
	}
	// A refusal keeps the posted form and says why.
	e.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) { return llm.Result{StopReason: "refusal"}, nil }
	body = autofillResult(t, a, tab, form).Body.String()
	if !strings.Contains(body, "Autofill failed: the model declined") || !strings.Contains(body, `value="shop"`) {
		t.Errorf("refusal: %s", body)
	}
}

// TestDeployTypesForm checks the Deploy form no longer picks the type,
// ports or database (issue #143): it links to the Docker tab, saving gives
// a project on an old Docker type its template, posted type fields are
// ignored, and a saved type nodes cannot run is pointed out.
func TestDeployTypesForm(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	prod, _ := approvedNode(t, e, "prod-1", store.NodeProd)
	tab := "/projects/" + itoa(pid) + "/deploy"
	body := a.get(tab).Body.String()
	if strings.Contains(body, `name="kind"`) || strings.Contains(body, `id="dp-app-port"`) || strings.Contains(body, `name="static_port"`) ||
		!strings.Contains(body, `href="/projects/`+itoa(pid)+`/docker"`) {
		t.Fatal("default form: wrong fields")
	}
	if rec := a.post(tab, url.Values{"kind": {"container"}, "prod_branch": {"prod"}, "prod_node": {itoa(prod)}, "app_port": {"3000"}, "static_port": {"9"}, "block_on": {"medium"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	c, _ := e.store.GetDeployConfig(ctx, pid)
	tmpl, err := e.store.GetContainerTemplate(ctx, pid)
	if err != nil || c.Kind != store.DeployCompose || c.StaticPort != 80 || len(tmpl.Spec.Services) != 1 || tmpl.Spec.Services[0].Preset != compose.PresetStatic {
		t.Fatalf("saved: %+v %+v %v", c, tmpl, err)
	}
	// A saved type nodes cannot run is pointed out.
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Blog", DefaultBranch: "main"})
	c, _ = e.store.GetDeployConfig(ctx, other)
	c.Kind = store.DeployCustom
	_ = e.store.SaveDeployConfig(ctx, c)
	if body := a.get("/projects/" + itoa(other) + "/deploy").Body.String(); !strings.Contains(body, "cannot run on a node") {
		t.Fatal("no notice for a custom type")
	}
}

// TestDevDeployOnRealMerges drives dev deploys through the real merge
// paths (issue #126): an engine merge step of an unattended run deploys
// to the dev node after the security review (dev-merged), and a merge on
// the Branches tab by an administrator deploys without it (dev).
func TestDevDeployOnRealMerges(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID, cfg.DevHealthURL = dev, ""
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wf, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Deliver"}, []store.Step{
		{Name: "Implement", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit},
		{Name: "Merge", Kind: store.StepMerge},
	})
	if err != nil {
		t.Fatal(err)
	}
	reviews := 0
	var mu sync.Mutex
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == deploy.ReviewModel:
			mu.Lock()
			reviews++
			mu.Unlock()
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.RunTool != nil && len(req.Tools) > 0:
			if !strings.Contains(req.System, "Dev: branch main on node dev-1") {
				t.Errorf("run step lacks the deployment note")
			}
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"cart.go","content":"package cart\n"}`)})
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "Done.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "ok", StopReason: "end_turn"}, nil
	}
	run, _ := e.store.CreateRun(ctx, wf, "webhook", "add a cart")
	e.startEngine()
	e.waitRun(run, store.RunSucceeded)
	e.waitGit(run) // the run records merged below
	waitDev := func(after int64) store.Deployment {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for {
			list, _ := e.store.ListDeployments(ctx, pid, 1)
			if len(list) == 1 && list[0].ID > after && list[0].Env == store.EnvDev {
				return e.waitDeployment(list[0].ID)
			}
			if time.Now().After(deadline) {
				t.Fatal("no dev deployment after the merge")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	d := waitDev(0)
	if d.Trigger != store.TriggerDevMerged || d.ReviewStatus != store.ReviewPassed || d.Status != store.DeploySucceeded || d.NodeID != dev {
		t.Fatalf("merge step deploy: %+v", d)
	}
	mu.Lock()
	if reviews != 1 {
		t.Fatalf("reviews %d", reviews)
	}
	mu.Unlock()

	// The Branches tab: the run branch gained its run records after the
	// merge step, so merging it again moves dev.
	rec := a.post("/projects/"+itoa(pid)+"/branches/merge", url.Values{"branch": {"agentflow/run-" + itoa(run)}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("branch merge: %d", rec.Code)
	}
	d2 := waitDev(d.ID)
	if d2.Trigger != store.TriggerDev || d2.ReviewStatus != store.ReviewSkipped || d2.Status != store.DeploySucceeded {
		t.Fatalf("branches tab deploy: %+v", d2)
	}
	mu.Lock()
	defer mu.Unlock()
	if reviews != 1 || len(nodes.all()) == 0 {
		t.Fatalf("reviews %d", reviews)
	}
}

// TestRetryFirewall checks a deployment's firewall step waits while the
// node's setup holds the lock, and fails on other errors at once.
func TestRetryFirewall(t *testing.T) {
	defer func(w, r time.Duration) { firewallWait, firewallRetry = w, r }(firewallWait, firewallRetry)
	firewallWait, firewallRetry = time.Second, time.Millisecond
	calls := 0
	var log strings.Builder
	err := retryFirewall(context.Background(), &log, func() (string, error) {
		calls++
		if calls < 3 {
			return "a setup is running on this node", nil
		}
		return "", nil
	})
	if err != nil || calls != 3 || strings.Count(log.String(), "waiting") != 1 {
		t.Fatalf("waited: %v after %d calls", err, calls)
	}
	calls = 0
	if err := retryFirewall(context.Background(), io.Discard, func() (string, error) { calls++; return "ufw failed", nil }); err == nil || calls != 1 {
		t.Fatalf("other error: %v after %d calls", err, calls)
	}
	firewallWait = 0
	if err := retryFirewall(context.Background(), io.Discard, func() (string, error) { return "a setup is running", nil }); err == nil {
		t.Fatal("waited forever")
	}
}

// autofillResult starts a settings autofill and polls until its result.
func autofillResult(t *testing.T, a *authed, tab string, form url.Values) *httptestRecorder {
	t.Helper()
	rec := a.post(tab+"/autofill", form)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `hx-get="`+tab+`/autofill"`) {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if rec = a.get(tab + "/autofill"); rec.Code != http.StatusNoContent {
			return rec
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("autofill still running")
	return nil
}

// TestDeployPushOffNote covers issue #141's report: with a remote and pushing
// off, the Deploy tab says that prod stays local (state, kept by issue #136).
func TestDeployPushOffNote(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	off, _ := e.store.CreateProject(ctx, store.Project{Name: "Off", DefaultBranch: "main", RepoURL: "https://git.example.com/o/off.git"})
	on, _ := e.store.CreateProject(ctx, store.Project{Name: "On", DefaultBranch: "main", RepoURL: "https://git.example.com/o/on.git", GitPush: true})
	if body := a.get("/projects/" + itoa(off) + "/branches").Body.String(); !strings.Contains(body, "stays local") {
		t.Error("push-off project lacks the stays-local note")
	}
	if body := a.get("/projects/" + itoa(on) + "/branches").Body.String(); strings.Contains(body, "stays local") {
		t.Error("push-on project shows the stays-local note")
	}
}
