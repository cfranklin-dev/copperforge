package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestDevNodeTools covers issue #128: an agent step with dev node tools
// runs read-only checks on the project's dev node (as coppersmith, output
// wrapped as data) and redeploys the dev branch there, always through the
// security review; without a dev node the tools are not offered and the
// prompt says why.
func TestDevNodeTools(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, nodes := deployProject(t, e, a)
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wf, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Troubleshoot"}, []store.Step{
		{Name: "Fix", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoRead, NodeTools: true},
	})
	if err != nil {
		t.Fatal(err)
	}

	// No dev node yet: no tools, and the prompt says why.
	var mu sync.Mutex
	var systems []string
	var results []llm.ToolResult
	reviews := 0
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.Model.ID == deploy.ReviewModel {
			mu.Lock()
			reviews++
			mu.Unlock()
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		}
		mu.Lock()
		systems = append(systems, req.System)
		mu.Unlock()
		names := map[string]bool{}
		for _, tl := range req.Tools {
			names[tl.Name] = true
		}
		if names[deploy.DevNodeCheck] && names[deployDevTool] {
			r1 := req.RunTool(ctx, llm.ToolCall{Name: deploy.DevNodeCheck, Input: json.RawMessage(`{"check":"container_logs","service":"copperforge-static-shop","lines":50}`)})
			r2 := req.RunTool(ctx, llm.ToolCall{Name: deployDevTool, Input: json.RawMessage(`{}`)})
			mu.Lock()
			results = append(results, r1, r2)
			mu.Unlock()
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	run, _ := e.store.CreateRun(ctx, wf, "manual", "why is dev down?")
	e.waitRun(run, store.RunSucceeded)
	if len(systems) != 1 || !strings.Contains(systems[0], "they are unavailable: the project has no dev node") {
		t.Fatalf("unavailable note missing: %v", systems)
	}

	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID = dev
	cfg.SkipReview = true // agent deployments are reviewed anyway
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	run, _ = e.store.CreateRun(ctx, wf, "manual", "why is dev down?")
	e.srv.engine.Notify()
	e.waitRun(run, store.RunSucceeded)
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(systems[len(systems)-1], "dev node dev-1") || len(results) != 2 {
		t.Fatalf("tools not offered: %d results\n%s", len(results), systems[len(systems)-1])
	}
	if r := results[0]; r.IsError || !strings.HasPrefix(r.Content, "<dev_node_output>") {
		t.Fatalf("check result: %+v", r)
	}
	var check bool
	for _, x := range nodes.all() {
		if strings.Contains(x.Script, "docker logs") && strings.Contains(x.Script, "copperforge-static-shop") {
			check = true
		}
	}
	if !check {
		t.Fatal("the check did not run docker logs on the node")
	}
	if r := results[1]; r.IsError || !strings.Contains(r.Content, "succeeded") || !strings.Contains(r.Content, "Security review: passed") {
		t.Fatalf("deploy result: %+v", r)
	}
	list, _ := e.store.ListDeployments(ctx, pid, 1)
	if len(list) != 1 || list[0].Trigger != store.TriggerDevAgent || list[0].NodeID != dev || list[0].ReviewStatus != store.ReviewPassed || reviews != 1 {
		t.Fatalf("agent deployment %+v (reviews %d)", list, reviews)
	}
}

// Leftover test steps (issue #128) fail loudly, are marked on the workflow
// page and logged at start; the old Dev & sandbox tab redirects to Deploy.
func TestRemovedSandboxLeftovers(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Old"},
		[]store.Step{{Name: "Test", Kind: store.StepTest, Command: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	if body := a.get("/workflows/" + itoa(wid)).Body.String(); !strings.Contains(body, "test (removed)") {
		t.Fatal("workflow page does not mark the test step")
	}
	e.srv.warnTestSteps(ctx)
	if evs, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 10}); len(evs) == 0 || !strings.Contains(evs[0].Message, "has test steps") {
		t.Fatalf("no startup warning: %+v", evs)
	}
	e.startEngine()
	run, _ := e.store.CreateRun(ctx, wid, "manual", "x")
	e.srv.engine.Notify()
	if r := e.waitRun(run, store.RunFailed); !strings.Contains(r.Error, "test steps were removed") {
		t.Fatalf("run error %q", r.Error)
	}
	for _, p := range []string{"/dev", "/sandbox"} {
		if rec := a.get("/projects/" + itoa(pid) + p); rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/projects/"+itoa(pid)+"/deploy" {
			t.Fatalf("%s: %d %s", p, rec.Code, rec.Header().Get("Location"))
		}
	}
	if body := a.get("/projects/" + itoa(pid)).Body.String(); strings.Contains(body, "Dev &amp; sandbox") {
		t.Fatal("the Dev & sandbox tab is still listed")
	}
}

// The per-step caps of the dev node tools.
func TestDevNodeToolCaps(t *testing.T) {
	e := newTestEnv(t)
	sess := &devNodeSession{s: e.srv, projectID: 1, checks: e.srv.deployer.NodeChecks(1, "/home/coppersmith/apps/x", nil, 0)}
	if r := sess.Run(context.Background(), llm.ToolCall{Name: deploy.DevNodeCheck, Input: json.RawMessage(`{"check":"system"}`)}); !r.IsError || !strings.Contains(r.Content, "used its 0 dev node checks") {
		t.Fatalf("check cap: %+v", r)
	}
	sess.deploys = maxAgentDeploys
	if r := sess.Run(context.Background(), llm.ToolCall{Name: deployDevTool, Input: json.RawMessage(`{}`)}); !r.IsError || !strings.Contains(r.Content, "used its 3 dev deployments") {
		t.Fatalf("deploy cap: %+v", r)
	}
}

// An exported file from before issue #128: its sandbox flag does not turn
// into dev node tools, and a test step is refused.
func TestImportLegacySandboxFlag(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	file := func(steps string) string {
		return `{"format":"` + exportFormat + `","version":` + itoa(exportVersion) + `,"workflows":[{"name":"Legacy","steps":[` + steps + `]}],` +
			`"agents":[{"name":"Coder2","model":"claude-opus-5-5","effort":"high","max_tokens":4000}]}`
	}
	rec := a.post("/projects/"+itoa(pid)+"/workflows/import", url.Values{"json": {file(
		`{"name":"Fix","kind":"agent","agent":"Coder2","prompt_template":"{{.Input}}","repo_access":"write","sandbox":true}`)}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	wfs, _ := e.store.ListWorkflows(ctx, pid)
	for _, w := range wfs {
		if w.Name == "Legacy" {
			steps, _ := e.store.ListSteps(ctx, w.ID)
			if len(steps) != 1 || steps[0].NodeTools {
				t.Fatalf("legacy sandbox flag became dev node tools: %+v", steps)
			}
		}
	}
	rec = a.post("/projects/"+itoa(pid)+"/workflows/import", url.Values{"json": {`{"format":"` + exportFormat + `","version":` + itoa(exportVersion) +
		`,"workflows":[{"name":"Legacy2","steps":[{"name":"Test","kind":"test","prompt_template":"","command":"test"}]}]}`}})
	if f := flashOf(rec); !strings.Contains(f, "Nothing imported") || !strings.Contains(f, "Test steps were removed") {
		t.Fatalf("test step import: %q", f)
	}
}
