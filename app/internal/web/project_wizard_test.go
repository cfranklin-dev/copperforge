package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/cloudflare/cftest"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// testPlan recommends an app with PostgreSQL and a Redis cache; Redis
// asks for a public port, which the wizard makes private (issue #147).
const testPlan = `{"summary":"A small guest book.","requirements":["Visitors can leave a message","Messages are kept in /data"],
"questions":[{"label":"Which language?","type":"choice","help":"Go is recommended.","options":["Go","Python"],"required":true},
{"label":"Moderate messages?","type":"yesno","help":"","options":[],"required":false}],
"containers":{"summary":"The app, its PostgreSQL database and a Redis cache for sessions.","template":{"postgres":16,
"volumes":[{"name":"data"},{"name":"cache"}],
"services":[{"name":"app","preset":"app","source":"build","image":"","context":".","dockerfile":"Dockerfile","command":[],"ports":[{"container":3000,"public":true,"primary":true}],
"mounts":[{"kind":"volume","source":"data","target":"/data","read_only":false}],"env":[{"key":"LOG_LEVEL","value":"info"}],"env_file":true,"database":true,"depends_on":["redis"]},
{"name":"redis","preset":"","source":"image","image":"redis:8-alpine","context":"","dockerfile":"","command":["redis-server"],"ports":[{"container":6379,"public":true,"primary":false}],
"mounts":[{"kind":"volume","source":"cache","target":"/data","read_only":false}],"env":[],"env_file":false,"database":false,"depends_on":[]}]}}}`

func wizardValues(extra url.Values) url.Values {
	v := url.Values{"name": {"Guest Book"}, "description": {"A guest book for our office."}, "containers": {"claude"},
		"dev_port": {"8081"}, "prod_port": {"80"}}
	for k, x := range extra {
		v[k] = x
	}
	return v
}

func htmxPost(a *authed, path string, v url.Values) *httptestRecorder {
	req := postForm(path, v)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

// TestProjectWizard covers issue #125 end to end: the required fields,
// Claude's plan as dynamic fields, Confirm and Build creating the project
// and its Initial build (the built-in app builder, then commit and merge),
// the dev deployment after the merge, the setup page and portal access.
func TestProjectWizard(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	nodes := &webNodes{s: e.srv}
	e.srv.deployer.Nodes = nodes
	e.srv.deployer.Poll = time.Millisecond
	uid, err := e.store.CreateUser(ctx, store.User{Username: "pat"}, "x")
	if err != nil {
		t.Fatal(err)
	}

	page := a.get("/projects/new").Body.String()
	for _, want := range []string{"Project name", "Deployment details", "Dev port", "Prod port", "Plan with Claude", `value="` + itoa(dev) + `" selected`,
		"App from Dockerfile", "Static site (nginx)", "plan with Claude (on the right)",
		`class="wizard-layout"`, `<div class="wizard-main">`, `<div class="wizard-side">`} { // issue #157: two columns
		if !strings.Contains(page, want) {
			t.Errorf("wizard lacks %q", want)
		}
	}
	// Issue #152: the fresh page asks js/wizard.js to refill it from the
	// browser's saved entries and offers Clear; issue #153: the review box.
	for _, want := range []string{"js/wizard.js", "data-wizard-restore", "data-wizard-clear", `name="skip_review"`, `name="made_in_off"`} {
		if !strings.Contains(page, want) {
			t.Errorf("wizard lacks %q", want)
		}
	}
	if strings.Contains(page, "Project type") || strings.Contains(page, "Public hostnames") {
		t.Error("the wizard still shows the project type, or hostnames without a Cloudflare token")
	}
	if rec := a.get("/projects/new/basic"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Repository URL") {
		t.Fatalf("basic form: %d", rec.Code)
	}
	if body := a.get("/projects").Body.String(); !strings.Contains(body, `href="/projects/new">New</a>`) || !strings.Contains(body, "New (basic)") {
		t.Fatal("projects page lacks the split New button")
	}

	// Required fields come first.
	if rec := htmxPost(a, "/projects/new/plan", url.Values{"name": {"X"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "Description is required") || len(e.fake.Calls()) != 0 {
		t.Fatalf("plan without the required fields: %d", rec.Code)
	}

	var mu sync.Mutex
	var planReqs []llm.Request
	builds := 0
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.OutputSchema != nil && req.Model.ID == planModel:
			mu.Lock()
			planReqs = append(planReqs, req)
			mu.Unlock()
			return llm.Result{Text: testPlan, StopReason: "end_turn", InputTokens: 900, OutputTokens: 300}, nil
		case req.Model.ID == deploy.ReviewModel:
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.RunTool != nil && strings.Contains(req.System, "first working version"):
			mu.Lock()
			builds++
			mu.Unlock()
			if req.Model.ID != "claude-opus-5-5" {
				t.Errorf("build step: model %s", req.Model.ID)
			}
			if !strings.Contains(req.Prompt, "Which language?") || !strings.Contains(req.Prompt, "Rust") || !strings.Contains(req.System, "3000/tcp public on 80 (prod) and 8081 (dev)") ||
				!strings.Contains(req.Prompt, "redis: image redis:8-alpine") || !strings.Contains(req.Prompt, "6379/tcp (private)") || !strings.Contains(req.Prompt, "managed PostgreSQL 16") {
				t.Errorf("build input lacks the specification or deployment note:\n%s", req.Prompt)
			}
			r := req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"Dockerfile","content":"FROM scratch\n"}`)})
			return llm.Result{Text: llm.ActivityLine(r.Summary) + "feat: first version", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "<description>x</description><context>x</context>", StopReason: "end_turn"}, nil
	}

	// The form posts the preset checked before planning; the first
	// recommendation replaces it.
	rec := htmxPost(a, "/projects/new/plan", wizardValues(url.Values{"containers": {"app"}, "app_port": {"8080"}}))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "A small guest book.") || !strings.Contains(body, "Which language?") ||
		!strings.Contains(body, `value="__other"`) || !strings.Contains(body, "Confirm and Build") {
		t.Fatalf("plan: %d %s", rec.Code, body)
	}
	// The recommendation is shown with the administrator's ports; Redis stays private.
	for _, want := range []string{"The app, its PostgreSQL database and a Redis cache", `value="claude" checked`, "3000/tcp public on 80 (prod) and 8081 (dev)",
		"6379/tcp (private)", "managed PostgreSQL 16", "LOG_LEVEL=info"} {
		if !strings.Contains(body, want) {
			t.Errorf("plan lacks %q", want)
		}
	}
	if !strings.Contains(planReqs[0].Prompt, "A guest book for our office.") || !strings.Contains(planReqs[0].Prompt, "Public port on the dev node: 8081") ||
		planReqs[0].OutputSchema["properties"].(map[string]any)["containers"] == nil {
		t.Fatalf("planner prompt: %s", planReqs[0].Prompt)
	}
	// Switching to a preset re-renders without losing the plan.
	if rec := htmxPost(a, "/projects/new/form", wizardValues(url.Values{"plan": {extractHidden(t, body, "plan")}, "containers": {"app"}, "app_port": {"5000"}})); !strings.Contains(rec.Body.String(), "5000/tcp public on 80 (prod) and 8081 (dev)") ||
		!strings.Contains(rec.Body.String(), "A small guest book.") {
		t.Fatalf("preset re-render: %s", rec.Body)
	}
	if strings.Contains(body, "data-wizard-restore") {
		t.Error("a re-rendered form asks to be refilled from the browser")
	}
	// What js/wizard.js posts on a fresh page (issue #152): the saved
	// entries, plan and answers included, come back as the whole form.
	restored := htmxPost(a, "/projects/new/form", wizardValues(url.Values{"plan": {extractHidden(t, body, "plan")}, "q1": {planOther},
		"q1_other": {"Rust"}, "q2": {"yes"}, "skip_review": {"on"}, "confirm": {"yes"}})).Body.String()
	for _, want := range []string{"A small guest book.", `value="Rust"`, `value="yes" checked`, `name="skip_review" checked`} {
		if !strings.Contains(restored, want) {
			t.Errorf("restored form lacks %q", want)
		}
	}
	if strings.Contains(restored, `value="yes" required checked`) || strings.Contains(restored, "data-wizard-restore") {
		t.Error("the restored form kept the confirm box or asks to be refilled again")
	}
	if u, _ := e.store.UsageSince(ctx, time.Now().Add(-time.Hour)); len(u) == 0 || u[0].Input != 900 {
		t.Fatalf("planner usage not recorded: %+v", u)
	}
	plan := extractHidden(t, body, "plan")

	// Planning again sends the answers and keeps them.
	rec = htmxPost(a, "/projects/new/plan", wizardValues(url.Values{"plan": {plan}, "q1": {planOther}, "q1_other": {"Rust"}, "q2": {"yes"}}))
	if rec.Code != http.StatusOK || !strings.Contains(planReqs[1].Prompt, "A: Rust") || !strings.Contains(rec.Body.String(), `value="Rust"`) {
		t.Fatalf("re-plan: %d %s", rec.Code, planReqs[1].Prompt)
	}

	// A tampered plan is refused; the required answer and the confirm box are checked.
	if rec := htmxPost(a, "/projects/new/build", wizardValues(url.Values{"plan": {`{"summary":"x","requirements":[],"questions":[],"evil":1}`}, "confirm": {"yes"}})); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("tampered plan: %d", rec.Code)
	}
	if rec := htmxPost(a, "/projects/new/build", wizardValues(url.Values{"plan": {plan}})); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "Answer this question.") || !strings.Contains(rec.Body.String(), "Confirm that the form") {
		t.Fatalf("missing answer and confirm: %d", rec.Code)
	}
	if ps, _ := e.store.ListProjects(ctx); len(ps) != 0 {
		t.Fatal("a refused build created a project")
	}

	e.startEngine()
	rec = htmxPost(a, "/projects/new/build", wizardValues(url.Values{"plan": {plan}, "q1": {planOther}, "q1_other": {"Rust"}, "q2": {"no"},
		"dev_node": {itoa(dev)}, "confirm": {"yes"}}))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Location"), "/setup") {
		t.Fatalf("build: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	ps, _ := e.store.ListProjects(ctx)
	if len(ps) != 1 {
		t.Fatalf("projects %+v", ps)
	}
	pid := ps[0].ID
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	// The recommended containers became the template, with only the
	// administrator's ports public; the database is on because the
	// administrator kept Claude's recommendation (issue #147).
	if cfg.SkipReview {
		t.Fatal("the review is skipped without the box ticked")
	}
	if !cfg.Enabled || cfg.Kind != store.DeployCompose || cfg.StaticPort != 80 || cfg.DevPort != 8081 || cfg.AppPort != 3000 || cfg.DevNodeID != dev ||
		!cfg.Database || cfg.DBMajor != 16 || len(cfg.ExtraProd) != 0 || len(cfg.ExtraDev) != 0 {
		t.Fatalf("deploy config %+v", cfg)
	}
	tmpl, err := e.store.GetContainerTemplate(ctx, pid)
	if err != nil || len(tmpl.Spec.Services) != 2 || len(tmpl.Spec.PublicPorts(compose.ScopeProd)) != 1 {
		t.Fatalf("template %+v %v", tmpl.Spec, err)
	}
	wf, err := e.store.GlobalWorkflow(ctx, pid, store.GlobalBuild)
	if err != nil {
		t.Fatal(err)
	}
	if steps, _ := e.store.ListSteps(ctx, wf.ID); len(steps) != 3 || steps[0].Builtin != profile.Build || steps[2].Kind != store.StepMerge {
		t.Fatalf("build workflow steps %+v", steps)
	}
	if list, _ := e.store.ListWorkflows(ctx, pid); strings.Contains(workflowNames(list), "Initial build") {
		t.Fatal("the internal build workflow is listed")
	}
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID})
	e.waitRun(runs[0].ID, store.RunSucceeded)

	// The setup page follows the dev deployment the merge started.
	deadline := time.Now().Add(30 * time.Second)
	var setup string
	for time.Now().Before(deadline) {
		setup = a.get("/projects/" + itoa(pid) + "/setup/status").Body.String()
		if strings.Contains(setup, "runs on the dev node") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(setup, "runs on the dev node dev-1") || strings.Contains(setup, "hx-trigger") {
		t.Fatalf("setup status: %s", setup)
	}
	mu.Lock()
	if builds != 1 {
		t.Fatalf("builds %d", builds)
	}
	mu.Unlock()
	deployed := false
	for _, x := range nodes.all() {
		if x.Release != nil {
			deployed = true
			if !strings.Contains(strings.Join(x.Env, " "), "COPPERFORGE_ENV=dev COPPERFORGE_PORTS=8081/tcp") {
				t.Fatalf("dev deploy did not use the dev port: %v", x.Env)
			}
		}
	}
	if !deployed {
		t.Fatal("nothing was deployed")
	}

	if !strings.Contains(a.get("/projects/"+itoa(pid)).Body.String(), `href="/projects/`+itoa(pid)+`/setup"`) {
		t.Fatal("the Info tab does not link the setup page")
	}
	// Portal access.
	if !strings.Contains(a.get("/projects/"+itoa(pid)+"/setup").Body.String(), "pat") {
		t.Fatal("setup page lacks the portal user")
	}
	if rec := a.post("/projects/"+itoa(pid)+"/setup/members", url.Values{"user": {itoa(uid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("members: %d", rec.Code)
	}
	if ok, _ := e.store.IsMember(ctx, uid, pid); !ok {
		t.Fatal("portal user not added")
	}
	if rec := a.post("/projects/"+itoa(pid)+"/setup/members", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("members: %d", rec.Code)
	}
	if ok, _ := e.store.IsMember(ctx, uid, pid); ok {
		t.Fatal("portal user not removed")
	}
}

func workflowNames(list []store.Workflow) string {
	var names []string
	for _, w := range list {
		names = append(names, w.Name)
	}
	return strings.Join(names, ",")
}

// extractHidden returns the value of a hidden input in an HTML page.
func extractHidden(t *testing.T, body, name string) string {
	t.Helper()
	marker := `name="` + name + `" value="`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("no hidden %s", name)
	}
	rest := body[i+len(marker):]
	v := rest[:strings.IndexByte(rest, '"')]
	return htmlUnescape(v)
}

func htmlUnescape(s string) string {
	r := strings.NewReplacer("&#34;", `"`, "&quot;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">", "&amp;", "&", "&#43;", "+")
	return r.Replace(s)
}

func TestDevAppURL(t *testing.T) {
	n := store.Node{EnrollIP: "203.0.113.5", Hostname: "dev-1"}
	for _, c := range []struct {
		cfg  store.DeployConfig
		want string
	}{
		{store.DeployConfig{StaticPort: 80, DevPort: 8081}, "http://203.0.113.5:8081/"},
		{store.DeployConfig{StaticPort: 80}, "http://203.0.113.5/"},
		{store.DeployConfig{StaticPort: 80, DevHealthURL: "https://dev.example.com/healthz?t=1"}, "https://dev.example.com/"},
	} {
		if got := devAppURL(c.cfg, n); got != c.want {
			t.Errorf("%+v: %q, want %q", c.cfg, got, c.want)
		}
	}
	if got := devAppURL(store.DeployConfig{StaticPort: 80}, store.Node{EnrollIP: "2001:db8::1"}); got != "http://[2001:db8::1]/" {
		t.Errorf("ipv6: %q", got)
	}
}

func TestParsePlan(t *testing.T) {
	p, err := parsePlan(testPlan)
	if err != nil || len(p.Questions) != 2 || p.Questions[0].ID != "q1" || len(p.Requirements) != 2 {
		t.Fatalf("%+v %v", p, err)
	}
	if back, err := parsePlan(p.raw()); err != nil || back.Questions[1].Label != "Moderate messages?" {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	for _, bad := range []string{
		`{"summary":"","requirements":[],"questions":[]}`,
		`{"summary":"x","requirements":[],"questions":[]} trailing`,
		`{"summary":"x","requirements":[],"questions":[{"label":"Q?","type":"choice","help":"","options":["one"],"required":false}]}`,
		`{"summary":"x","requirements":[],"questions":[{"label":"Q?","type":"shell","help":"","options":[],"required":false}]}`,
	} {
		if _, err := parsePlan(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// Without deployments the setup page says the build is not deployed.
func TestProjectSetupWithoutDeployments(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.OutputSchema != nil && req.Model.ID == planModel {
			return llm.Result{Text: `{"summary":"A site.","requirements":[],"questions":[]}`, StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "feat: site", StopReason: "end_turn"}, nil
	}
	v := url.Values{"name": {"Site"}, "description": {"A site."}, "containers": {"static"}, "dev_port": {"80"}, "prod_port": {"80"}}
	rec := htmxPost(a, "/projects/new/plan", v)
	if !strings.Contains(rec.Body.String(), "Deployments are off for this instance") || !strings.Contains(rec.Body.String(), "Nothing left to decide") {
		t.Fatalf("plan: %s", rec.Body)
	}
	v.Set("plan", extractHidden(t, rec.Body.String(), "plan"))
	v.Set("confirm", "yes")
	e.startEngine()
	if rec := htmxPost(a, "/projects/new/build", v); rec.Code != http.StatusOK {
		t.Fatalf("build: %d", rec.Code)
	}
	ps, _ := e.store.ListProjects(ctx)
	if cfg, _ := e.store.GetDeployConfig(ctx, ps[0].ID); cfg.Enabled {
		t.Fatal("deployments turned on without a node")
	}
	if tmpl, _ := e.store.GetContainerTemplate(ctx, ps[0].ID); len(tmpl.Spec.Services) != 1 || tmpl.Spec.Services[0].Preset != compose.PresetStatic {
		t.Fatalf("static preset not used: %+v", tmpl.Spec)
	}
	wf, _ := e.store.GlobalWorkflow(ctx, ps[0].ID, store.GlobalBuild)
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID})
	e.waitRun(runs[0].ID, store.RunSucceeded)
	if body := a.get("/projects/" + itoa(ps[0].ID) + "/setup").Body.String(); !strings.Contains(body, "No dev node was picked") {
		t.Fatalf("setup: %s", body)
	}
}

// A user's own workflow named like the internal Initial build is never
// adopted by the startup sync (only the wizard creates that workflow).
func TestStartupSyncLeavesUserInitialBuild(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Mine", DefaultBranch: "main"})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", MaxTokens: 4000})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Initial build"},
		[]store.Step{{Name: "Mine", AgentID: aid, PromptTemplate: "{{.Input}}"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.syncGlobalWorkflows(ctx); err != nil {
		t.Fatal(err)
	}
	wf, _ := e.store.GetWorkflow(ctx, wid)
	steps, _ := e.store.ListSteps(ctx, wid)
	if wf.GlobalKey != "" || len(steps) != 1 || steps[0].Name != "Mine" {
		t.Fatalf("user workflow changed: %+v %+v", wf, steps)
	}
}

// schemaLimits counts what structured outputs limit per request: optional
// parameters (at most 24) and parameters with union types (at most 16).
func schemaLimits(v any) (optional, unions int) {
	switch x := v.(type) {
	case map[string]any:
		if _, ok := x["anyOf"]; ok {
			unions++
		}
		if _, ok := x["type"].([]string); ok {
			unions++
		}
		if props, ok := x["properties"].(map[string]any); ok {
			req, _ := x["required"].([]string)
			for k, p := range props {
				if !slices.Contains(req, k) {
					optional++
				}
				o, u := schemaLimits(p)
				optional, unions = optional+o, unions+u
			}
		}
		if items, ok := x["items"]; ok {
			o, u := schemaLimits(items)
			optional, unions = optional+o, unions+u
		}
	}
	return
}

// The planner's schema must compile: the API refuses more than 24
// optional parameters or 16 union types in one request.
func TestPlanSchemaLimits(t *testing.T) {
	if opt, un := schemaLimits(planSchema); opt > 24 || un > 16 {
		t.Fatalf("planSchema has %d optional parameters and %d unions", opt, un)
	}
	if opt, _ := schemaLimits(planSchema); opt != 0 {
		t.Logf("planSchema has %d optional parameters", opt)
	}
}

func TestParsePlanContainers(t *testing.T) {
	p, err := parsePlan(testPlan)
	if err != nil || p.Containers == nil || p.ContainersErr != "" {
		t.Fatalf("%+v %v", p, err)
	}
	if back, err := parsePlan(p.raw()); err != nil || back.Containers == nil || len(back.Containers.Template.Services) != 2 {
		t.Fatalf("round trip: %+v %v", back, err)
	}
	// Ports come from the administrator: the primary one is public on
	// them, everything else private.
	tm, err := applyWizardPorts(p.Containers.Template, 8081, 80)
	if err != nil || len(tm.PublicPorts(compose.ScopeProd)) != 1 || tm.PublicPorts(compose.ScopeProd)[0] != 80 || tm.PublicPorts(compose.ScopeDev)[0] != 8081 {
		t.Fatalf("ports %+v %v", tm, err)
	}
	// A static service is the preset's own, whatever the reply says.
	st, err := parsePlan(`{"summary":"x","requirements":[],"questions":[],"containers":{"summary":"nginx","template":{"services":[{"name":"web","preset":"static","source":"image","image":"nginx:latest","ports":[{"container":80,"public":true,"primary":true}]}]}}}`)
	if err != nil || st.Containers == nil || st.Containers.Template.Services[0].Image != compose.StaticImage || len(st.Containers.Template.Services[0].Command) == 0 {
		t.Fatalf("static %+v %v %s", st.Containers, err, st.ContainersErr)
	}
	// Unusable recommendations leave the plan and the presets.
	for _, bad := range []string{
		`{"summary":"x","template":{"services":[{"name":"app","source":"build","privileged":true}]}}`,
		`{"summary":"x","template":{"postgres":9,"services":[{"name":"app","source":"build","ports":[{"container":80}]}]}}`,
		`{"summary":"x","template":{"services":[{"name":"w","source":"image","image":"busybox"}]}}`,
		`{"summary":"","template":{"services":[]}}`,
	} {
		p, err := parsePlan(`{"summary":"x","requirements":[],"questions":[],"containers":` + bad + `}`)
		if err != nil || p.Containers != nil || p.ContainersErr == "" {
			t.Errorf("accepted %s: %+v %v", bad, p.Containers, err)
		}
		if back, _ := parsePlan(p.raw()); back.ContainersErr != p.ContainersErr {
			t.Errorf("the reason is lost through the form: %q", back.ContainersErr)
		}
	}
}

// TestProjectWizardHostnames covers the optional tunnel hostnames (issue
// #147): shown with a Cloudflare token, refused while the node's tunnel is
// off, and created as routes with their DNS records with the project.
func TestProjectWizardHostnames(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	f := cftest.New(t)
	e.srv.cfBase = f.URL
	if rec := a.post("/settings/cloudflare", url.Values{"cf_account": {cftest.Account}, "cf_token": {cftest.Token}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save cloudflare: %d", rec.Code)
	}
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.OutputSchema != nil && req.Model.ID == planModel {
			return llm.Result{Text: `{"summary":"A site.","requirements":[],"questions":[]}`, StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "feat: site", StopReason: "end_turn"}, nil
	}
	v := url.Values{"name": {"Site"}, "description": {"A site."}, "containers": {"static"}, "dev_port": {"8080"}, "prod_port": {"80"}, "dev_node": {itoa(dev)}}
	rec := htmxPost(a, "/projects/new/plan", v)
	body := rec.Body.String()
	if !strings.Contains(body, "Public hostnames") || !strings.Contains(body, ".example.com") || !strings.Contains(body, "tunnel of dev-1 is not on") {
		t.Fatalf("hostname fields: %s", body)
	}
	v.Set("plan", extractHidden(t, body, "plan"))
	v.Set("confirm", "yes")
	v.Set("dev_host", "guest")
	v.Set("dev_zone", "example.com")
	if rec := htmxPost(a, "/projects/new/build", v); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "tunnel is not on") {
		t.Fatalf("hostname without a tunnel: %d %s", rec.Code, rec.Body)
	}
	// Turn the node's tunnel on (as the Tunnels tab would).
	c, _ := e.srv.cfClient(ctx)
	tun, err := c.CreateTunnel(ctx, "copperforge-dev-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.StartTunnel(ctx, dev, tun.Name); err != nil {
		t.Fatal(err)
	}
	_ = e.store.SetTunnelID(ctx, dev, tun.ID)
	_ = e.store.FinishTunnel(ctx, dev, "2026.11.2", "")
	// With the tunnel on, an empty name is no hostname (the domain select
	// always posts a value): checked here without building.
	empty := url.Values{}
	for k, x := range v {
		empty[k] = x
	}
	empty.Set("dev_host", "")
	ef := formData{Values: empty, Errors: formErrors{}}
	if zs := e.srv.checkWizardHosts(ctx, ef, parseWizardFields(ef).Hosts); len(ef.Errors) != 0 || zs != nil {
		t.Fatalf("an empty hostname was checked: %v", ef.Errors)
	}
	// "@" is the domain itself (issue #151): allowed beside its mail
	// records, refused beside an address record Copperforge did not make.
	empty.Set("dev_host", "@")
	mx := f.AddRecord("zone1", "MX", "example.com", "mail.example.org", "")
	ef = formData{Values: empty, Errors: formErrors{}}
	hosts := parseWizardFields(ef).Hosts
	if e.srv.checkWizardHosts(ctx, ef, hosts); len(ef.Errors) != 0 || hosts[0].Hostname() != "example.com" {
		t.Fatalf("apex hostname: %v %q", ef.Errors, hosts[0].Hostname())
	}
	addr := f.AddRecord("zone1", "A", "example.com", "192.0.2.1", "")
	ef = formData{Values: empty, Errors: formErrors{}}
	if e.srv.checkWizardHosts(ctx, ef, parseWizardFields(ef).Hosts); !strings.Contains(ef.Errors["dev_host"], "Copperforge did not create") {
		t.Fatalf("apex beside a foreign A record: %v", ef.Errors)
	}
	delete(f.Records, mx)
	delete(f.Records, addr)
	v.Set("dev_zone", "nope.org")
	if rec := htmxPost(a, "/projects/new/build", v); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "domains the API token can edit") {
		t.Fatalf("unknown zone: %d", rec.Code)
	}
	// A record Copperforge did not create refuses the name before the
	// project exists.
	v.Set("dev_zone", "example.com")
	v.Set("dev_host", "mail")
	foreign := f.AddRecord("zone1", "A", "mail.example.com", "192.0.2.1", "")
	if rec := htmxPost(a, "/projects/new/build", v); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Copperforge did not create") {
		t.Fatalf("foreign record: %d", rec.Code)
	}
	delete(f.Records, foreign)
	v.Set("dev_host", "guest")
	if ps, _ := e.store.ListProjects(ctx); len(ps) != 0 {
		t.Fatal("a refused build created a project")
	}
	e.startEngine()
	if rec := htmxPost(a, "/projects/new/build", v); rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Location"), "/setup") {
		t.Fatalf("build: %d %s", rec.Code, rec.Body)
	}
	ps, _ := e.store.ListProjects(ctx)
	routes, _ := e.store.ProjectRoutes(ctx, ps[0].ID)
	if len(routes) != 1 || routes[0].Hostname != "guest.example.com" || routes[0].Env != store.EnvDev || routes[0].NodeID != dev || routes[0].DNSState != store.DNSOK {
		t.Fatalf("routes %+v", routes)
	}
	if _, ok := f.RecordByName("guest.example.com"); !ok {
		t.Fatal("no DNS record")
	}
	found := false
	for _, rule := range f.Ingress(tun.ID) {
		if rule["hostname"] == "guest.example.com" && rule["service"] == "http://localhost:8080" {
			found = true
		}
	}
	if !found {
		t.Fatalf("ingress %v", f.Ingress(tun.ID))
	}
}

// TestProjectWizardSkipReview: ticking "Skip the security review" (issue
// #153) saves the project's skip setting with the deployment settings, and
// "Leave out the footer" (issue #189) turns the footer off before the build.
func TestProjectWizardSkipReview(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		return llm.Result{Text: testPlan, StopReason: "end_turn"}, nil
	}
	plan := extractHidden(t, htmxPost(a, "/projects/new/plan", wizardValues(nil)).Body.String(), "plan")
	rec := htmxPost(a, "/projects/new/build", wizardValues(url.Values{"plan": {plan}, "q1": {"Go"}, "skip_review": {"on"}, "made_in_off": {"on"}, "confirm": {"yes"}}))
	if rec.Code != http.StatusOK || rec.Header().Get("HX-Location") == "" {
		t.Fatalf("build: %d %s", rec.Code, rec.Body)
	}
	ps, _ := e.store.ListProjects(ctx)
	if len(ps) != 1 {
		t.Fatalf("projects %+v", ps)
	}
	if !ps[0].NoMadeIn {
		t.Error("the footer is still on")
	}
	if cfg, err := e.store.GetDeployConfig(ctx, ps[0].ID); err != nil || !cfg.SkipReview {
		t.Fatalf("skip review not saved: %+v %v", cfg, err)
	}
	if !strings.Contains(a.get("/projects/"+itoa(ps[0].ID)+"/logs").Body.String(), "without a security review") {
		t.Error("the choice is not in the project's log")
	}
}
