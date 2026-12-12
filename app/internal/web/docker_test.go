package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// mainFile reads a file at the tip of a project's main branch.
func mainFile(t *testing.T, e *testEnv, pid int64, path string) string {
	t.Helper()
	b, _ := e.srv.repos.Manager().ReadFile(pid, "main", path)
	return string(b)
}

// TestDockerTab covers the Docker tab (issue #143): a preset creates the
// template and commits the compiled compose files to the default branch,
// the deployment settings follow it, a service is edited (ports, mounts,
// environment) with field and template errors shown unsaved, storage
// adds a volume and a network, hand-edited files show as drift until
// recompiled, and a service is removed.
func TestDockerTab(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "Dockerfile", "FROM scratch\n")
	base := "/projects/" + itoa(pid) + "/docker"

	body := a.get(base).Body.String()
	for _, want := range []string{`id="docker-template"`, "No container template yet", `action="` + base + `/services"`, "App from Dockerfile"} {
		if !strings.Contains(body, want) {
			t.Errorf("empty tab lacks %q", want)
		}
	}
	if strings.Contains(body, `value="postgres"`) || strings.Contains(body, `value="custom"`) {
		t.Error("the database or a custom service offered before the app")
	}
	if !strings.Contains(a.get("/projects/"+itoa(pid)).Body.String(), `href="`+base+`"`) {
		t.Error("the project lacks the Docker tab")
	}

	// The app preset: saved, committed, the settings follow.
	rec := a.post(base+"/services", url.Values{"preset": {compose.PresetApp}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(flashOf(rec), "Committed the compose files to main") {
		t.Fatalf("add app: %d %q %s", rec.Code, flashOf(rec), rec.Body)
	}
	tmpl, err := e.store.GetContainerTemplate(ctx, pid)
	if err != nil || len(tmpl.Spec.Services) != 1 || tmpl.CompiledCommit == "" {
		t.Fatalf("template: %+v %v", tmpl, err)
	}
	app := tmpl.Spec.Services[0].Name
	if c, _ := e.store.GetDeployConfig(ctx, pid); c.Kind != store.DeployCompose || c.StaticPort == 0 {
		t.Fatalf("config: %+v", c)
	}
	files, _ := compose.Compile(tmpl.Spec, "shop")
	if got := mainFile(t, e, pid, compose.BaseFile); got != files.Base || mainFile(t, e, pid, compose.ProdFile) != files.Prod {
		t.Fatalf("committed compose file:\n%s\nwant\n%s", got, files.Base)
	}
	body = a.get(base).Body.String()
	for _, want := range []string{`id="docker-service-` + app + `"`, "copperforge-shop_" + app, `id="docker-files"`, compose.BaseFile, `id="docker-ports"`, `value="custom"`} {
		if !strings.Contains(body, want) {
			t.Errorf("tab lacks %q", want)
		}
	}
	if strings.Contains(body, "differ from the template") {
		t.Error("drift right after compiling")
	}
	if body := a.get(base + "?edit=" + app).Body.String(); !strings.Contains(body, `id="docker-edit"`) || !strings.Contains(body, `name="p0_container"`) {
		t.Fatal("no service form")
	}

	// Storage: a volume and an internal network.
	if rec := a.post(base+"/storage", url.Values{"rows_v": {"2"}, "v0_name": {"data"}, "rows_n": {"2"}, "n0_name": {"back"}, "n0_internal": {"on"}, "n1_name": {"front"}, "postgres": {"0"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("storage: %d %s", rec.Code, rec.Body)
	}

	// The service form: a bad port is a field error, an undeclared
	// volume a template error; nothing saved either time.
	svc := func(extra url.Values) url.Values {
		v := url.Values{"name": {app}, "source": {"build"}, "context": {"."}, "dockerfile": {"Dockerfile"}, "restart": {"unless-stopped"},
			"rows_p": {"2"}, "p0_container": {"3000"}, "p0_proto": {"tcp"}, "p0_public": {"on"}, "p0_prod": {"8085"}, "primary": {"0"},
			"rows_m": {"1"}, "rows_e": {"1"}, "env_file": {"on"}}
		for k, vals := range extra {
			v[k] = vals
		}
		return v
	}
	before, _ := e.store.GetContainerTemplate(ctx, pid)
	if rec := a.post(base+"/services/"+app, svc(url.Values{"p1_container": {"70000"}})); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Container port must be") {
		t.Fatalf("bad port: %d", rec.Code)
	}
	if rec := a.post(base+"/services/"+app, svc(url.Values{"m0_kind": {"volume"}, "m0_source": {"nope"}, "m0_target": {"/data"}})); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), `class="alert error small"`) {
		t.Fatalf("undeclared volume: %d %s", rec.Code, rec.Body)
	}
	if cur, _ := e.store.GetContainerTemplate(ctx, pid); cur.Spec.JSON() != before.Spec.JSON() {
		t.Fatal("an invalid service was saved")
	}
	rec = a.post(base+"/services/"+app, svc(url.Values{"p1_container": {"9000"}, "p1_proto": {"udp"}, "p1_public": {"on"}, "p1_prod": {"9000"}, "p1_dev": {"9001"},
		"m0_kind": {"volume"}, "m0_source": {"data"}, "m0_target": {"/data"}, "e0_scope": {"prod"}, "e0_key": {"MODE"}, "e0_value": {"a$b"}, "networks": {"back", "front"}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save service: %d %s", rec.Code, rec.Body)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); c.StaticPort != 8085 || c.AppPort != 3000 || len(c.ExtraDev) != 1 || c.ExtraDev[0].String() != "9001/udp" {
		t.Fatalf("config after the edit: %+v", c)
	}
	prod := mainFile(t, e, pid, compose.ProdFile)
	if !strings.Contains(prod, `"8085:3000/tcp"`) || !strings.Contains(prod, `"9000:9000/udp"`) || !strings.Contains(prod, `"a$$b"`) {
		t.Fatalf("prod file:\n%s", prod)
	}
	if b := mainFile(t, e, pid, compose.BaseFile); !strings.Contains(b, `"copperforge-shop_data"`) || !strings.Contains(b, `"internal": true`) && !strings.Contains(b, `internal: true`) {
		t.Fatalf("base file:\n%s", b)
	}

	// Edited by hand: drift until recompiled.
	commitToMain(t, e, pid, "agentflow/run-2", compose.BaseFile, "services: {}\n")
	if body := a.get(base).Body.String(); !strings.Contains(body, "differ from the template") {
		t.Fatal("no drift notice")
	}
	if rec := a.post(base+"/compile", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed recompile: %d", rec.Code)
	}
	if rec := a.post(base+"/compile", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther || !strings.Contains(flashOf(rec), "Committed") {
		t.Fatalf("recompile: %d %q", rec.Code, flashOf(rec))
	}
	if body := a.get(base).Body.String(); strings.Contains(body, "differ from the template") {
		t.Fatal("drift after recompiling")
	}

	// A second service, then removed.
	if rec := a.post(base+"/services", url.Values{"preset": {compose.PresetRedis}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add redis: %d %s", rec.Code, rec.Body)
	}
	cur, _ := e.store.GetContainerTemplate(ctx, pid)
	if len(cur.Spec.Services) != 2 {
		t.Fatalf("services: %+v", cur.Spec.Services)
	}
	if rec := a.post(base+"/services/"+cur.Spec.Services[1].Name+"/delete", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
	if cur, _ := e.store.GetContainerTemplate(ctx, pid); len(cur.Spec.Services) != 1 {
		t.Fatalf("after remove: %+v", cur.Spec.Services)
	}
	if rec := a.post(base+"/services/nope/delete", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing service: %d", rec.Code)
	}
}

// TestDockerProposals covers proposals (issue #143): a run's
// propose_container_template call (invalid templates refused, at most
// maxStepProposals per step) stores a pending proposal that changes
// nothing, the tab shows its diff, accepting saves and commits it once,
// and rejecting changes nothing. Projects that do not deploy to nodes get
// no tool.
func TestDockerProposals(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	base := "/projects/" + itoa(pid) + "/docker"
	before, _ := e.store.GetContainerTemplate(ctx, pid)

	ts := templateTools{e.srv}.Open(ctx, store.Run{ProjectID: pid}, store.RunStep{})
	if ts == nil || !ts.IsTool(proposeTemplateTool) || len(ts.Tools()) != 1 || !strings.Contains(ts.Instructions(), `"services"`) {
		t.Fatalf("tool session: %+v", ts)
	}
	call := func(in string) llm.ToolResult {
		return ts.Run(ctx, llm.ToolCall{Name: proposeTemplateTool, Input: json.RawMessage(in)})
	}
	if r := call(`{"summary":"x","template":{"services":[{"name":"Bad","source":"build"}]}}`); !r.IsError || !strings.Contains(r.Content, "not valid") {
		t.Fatalf("invalid: %+v", r)
	}
	if r := call(`{"summary":"x","template":{"services":[{"name":"web","source":"image","image":"nginx","privileged":true}]}}`); !r.IsError {
		t.Fatalf("unknown field accepted: %+v", r)
	}
	spec := compose.FromLegacy(store.DeployContainer, 3000, 8090, 0, false, 0)
	in, _ := json.Marshal(map[string]any{"summary": "Build the app from its Dockerfile.", "template": json.RawMessage(spec.JSON())})
	r := call(string(in))
	if r.IsError || !strings.Contains(r.Content, "Proposal #1 recorded") {
		t.Fatalf("propose: %+v", r)
	}
	if r := call(string(in)); r.IsError || !strings.Contains(r.Content, "Proposal #2") {
		t.Fatalf("second: %+v", r)
	}
	if r := call(string(in)); r.IsError {
		t.Fatalf("third: %+v", r)
	}
	if r := call(string(in)); !r.IsError || !strings.Contains(r.Content, "made its 3 proposals") {
		t.Fatalf("over the step's limit: %+v", r)
	}
	if cur, _ := e.store.GetContainerTemplate(ctx, pid); cur.Spec.JSON() != before.Spec.JSON() {
		t.Fatal("a proposal changed the template")
	}
	ps, _ := e.store.ListTemplateProposals(ctx, pid, 10)
	if len(ps) != 3 || ps[2].Source != store.ProposalFromRun {
		t.Fatalf("proposals: %+v", ps)
	}

	body := a.get(base).Body.String()
	for _, want := range []string{`id="docker-proposal-1"`, "Build the app from its Dockerfile.", "from a run", `action="` + base + `/proposals/1/accept"`, "3 proposal(s) waiting"} {
		if !strings.Contains(body, want) {
			t.Errorf("tab lacks %q", want)
		}
	}
	if rec := a.post(base+"/proposals/1/accept", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed accept: %d", rec.Code)
	}
	if rec := a.post(base+"/proposals/2/reject", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("reject: %d", rec.Code)
	}
	if rec := a.post(base+"/proposals/1/accept", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther || !strings.Contains(flashOf(rec), "Proposal #1 accepted") {
		t.Fatalf("accept: %d %q", rec.Code, flashOf(rec))
	}
	cur, _ := e.store.GetContainerTemplate(ctx, pid)
	if cur.Spec.JSON() != spec.JSON() || !strings.Contains(mainFile(t, e, pid, compose.ProdFile), `"8090:3000/tcp"`) {
		t.Fatalf("accepted template: %s", cur.Spec.JSON())
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); c.StaticPort != 8090 {
		t.Fatalf("config: %+v", c)
	}
	if f := flashOf(a.post(base+"/proposals/1/accept", url.Values{"confirm": {"yes"}})); !strings.Contains(f, "already accepted") {
		t.Fatalf("accepted twice: %q", f)
	}
	if p, _ := e.store.GetTemplateProposal(ctx, pid, 2); p.Status != store.ProposalRejected {
		t.Fatalf("rejected: %+v", p)
	}

	// No tool for a project that does not deploy to nodes.
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Notes", DefaultBranch: "main"})
	c, _ := e.store.GetDeployConfig(ctx, other)
	c.Target = "ssh"
	_ = e.store.SaveDeployConfig(ctx, c)
	if c, _ := e.store.GetDeployConfig(ctx, other); c.Target == store.TargetNode {
		t.Skip("every project targets nodes")
	}
	if ts := (templateTools{e.srv}).Open(ctx, store.Run{ProjectID: other}, store.RunStep{}); ts != nil {
		t.Fatal("a tool for a project that does not deploy to nodes")
	}
}
