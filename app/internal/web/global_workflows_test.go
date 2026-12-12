package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// legacyQuickSteps is a project's issue #74 copy of a quick workflow as the
// agent rework left it: the old steps, all on the Coder.
func legacyQuickSteps(t *testing.T, e *testEnv, bp seed.Blueprint) []store.Step {
	t.Helper()
	coder, err := e.srv.builtinAgentID(t.Context(), store.BuiltinCoder)
	if err != nil {
		t.Fatal(err)
	}
	var steps []store.Step
	for _, b := range bp.Steps {
		st := store.Step{Name: b.Name, Kind: b.Kind, PromptTemplate: b.Template, RepoAccess: b.RepoAccess, RequiresApproval: b.Approval}
		if b.Kind == "" {
			st.AgentID = coder
		}
		steps = append(steps, st)
	}
	return steps
}

// TestGlobalWorkflowSync checks issue #122's startup sync on an existing
// installation: an unedited issue #74 copy of a quick workflow becomes the
// shared workflow with the new steps (keeping its runs and ticket trigger),
// an edited copy stays the project's own with the built-in added next to
// it, a project with neither gets both with default ticket triggers,
// tampered steps are restored, and a second sync changes nothing.
func TestGlobalWorkflowSync(t *testing.T) {
	e := newTestEnv(t, withPassword)
	ctx := t.Context()
	pid, err := e.store.CreateProject(ctx, store.Project{Name: "Old", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	gs := seed.GlobalWorkflows()
	oldBug, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Quick bug fix"}, legacyQuickSteps(t, e, gs[0].Legacy[0]))
	if err != nil {
		t.Fatal(err)
	}
	featSteps := legacyQuickSteps(t, e, gs[1].Legacy[0])
	featSteps[0].PromptTemplate = "My own prompt {{.Input}}"
	oldFeat, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Quick feature"}, featSteps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.CreateRunWithVars(ctx, oldBug, "manual", "x", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetTicketTriggers(ctx, pid, map[string]int64{"bug": oldBug, "feature": oldFeat}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := e.store.CreateProject(ctx, store.Project{Name: "Fresh", DefaultBranch: "main"})

	n, err := e.srv.syncGlobalWorkflows(ctx)
	if err != nil || n != 4 {
		t.Fatalf("sync = %d, %v", n, err)
	}
	g, err := e.store.GlobalWorkflow(ctx, pid, store.GlobalBugFix)
	if err != nil || g.ID != oldBug || g.Name != "Quick bug fix" {
		t.Fatalf("bug fix not adopted: %+v %v", g, err)
	}
	if steps, _ := e.store.ListSteps(ctx, oldBug); len(steps) != 5 || steps[0].Name != "Code" {
		t.Fatalf("adopted steps: %+v", steps)
	}
	if runs, _ := e.store.ListRuns(ctx, store.RunFilter{WorkflowID: oldBug}); len(runs) != 1 {
		t.Fatal("adopted workflow lost its runs")
	}
	f, err := e.store.GlobalWorkflow(ctx, pid, store.GlobalFeature)
	if err != nil || f.ID == oldFeat || f.Name != "Quick feature (built-in)" {
		t.Fatalf("quick feature: %+v %v", f, err)
	}
	if mine, _ := e.store.GetWorkflow(ctx, oldFeat); mine.IsGlobal() || mine.Name != "Quick feature" {
		t.Fatalf("edited copy changed: %+v", mine)
	}
	trig, _ := e.store.TicketTriggers(ctx, pid)
	if trig["bug"].WorkflowID != oldBug || trig["feature"].WorkflowID != oldFeat {
		t.Fatalf("triggers moved: %+v", trig)
	}
	fb, _ := e.store.GlobalWorkflow(ctx, fresh, store.GlobalBugFix)
	ff, _ := e.store.GlobalWorkflow(ctx, fresh, store.GlobalFeature)
	if trig, _ := e.store.TicketTriggers(ctx, fresh); trig["bug"].WorkflowID != fb.ID || trig["feature"].WorkflowID != ff.ID || fb.ID == 0 {
		t.Fatalf("fresh project triggers: %+v", trig)
	}

	// A removed trigger and a disabled workflow stay that way.
	if err := e.store.SetTicketTriggers(ctx, fresh, map[string]int64{"bug": fb.ID}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetWorkflowDisabled(ctx, fb.ID, true); err != nil {
		t.Fatal(err)
	}

	// Tampered steps are restored from the definition.
	if err := e.store.ReplaceSteps(ctx, f.ID, featSteps[:1]); err != nil {
		t.Fatal(err)
	}
	if n, err := e.srv.syncGlobalWorkflows(ctx); err != nil || n != 1 {
		t.Fatalf("resync = %d, %v", n, err)
	}
	if steps, _ := e.store.ListSteps(ctx, f.ID); len(steps) != 5 {
		t.Fatalf("steps not restored: %d", len(steps))
	}
	// The Coder step has dev node tools (issue #165), also on a copy synced
	// from before; no other step does.
	for _, id := range []int64{oldBug, f.ID, fb.ID} {
		steps, _ := e.store.ListSteps(ctx, id)
		for i, st := range steps {
			if st.NodeTools != (i == 0) {
				t.Fatalf("workflow %d step %q: node tools %v", id, st.Name, st.NodeTools)
			}
		}
	}
	// A copy synced before issue #165 (Code without dev node tools) is updated.
	old, _ := e.store.ListSteps(ctx, fb.ID)
	old[0].NodeTools = false
	if err := e.store.ReplaceSteps(ctx, fb.ID, old); err != nil {
		t.Fatal(err)
	}
	if n, err := e.srv.syncGlobalWorkflows(ctx); err != nil || n != 1 {
		t.Fatalf("sync after #165 = %d, %v", n, err)
	}
	if steps, _ := e.store.ListSteps(ctx, fb.ID); !steps[0].NodeTools {
		t.Fatal("node tools not synced")
	}
	if n, err := e.srv.syncGlobalWorkflows(ctx); err != nil || n != 0 {
		t.Fatalf("idempotent sync = %d, %v", n, err)
	}
	if trig, _ := e.store.TicketTriggers(ctx, fresh); len(trig) != 1 {
		t.Fatalf("removed trigger came back: %+v", trig)
	}
	if w, _ := e.store.GetWorkflow(ctx, fb.ID); !w.Disabled {
		t.Fatal("disabled workflow re-enabled by sync")
	}
}

// TestUpgradeAfterRevert starts from the state the revert of issues #117
// and #118 left (migration 0043): ordinary "Bug fix" / "Add feature"
// workflows with the reviewed steps holding the ticket triggers, a "Resolve
// merge conflict" and an "Update docs" workflow, and the old agents. After
// startup (seed.Install, then the workflow sync) every project has exactly
// one global per key with the triggers on it, the resolver and docs
// workflows run built-in profiles and are hidden, no old agent is left, and
// a second start changes nothing.
func TestUpgradeAfterRevert(t *testing.T) {
	e := newTestEnv(t, withPassword)
	ctx := t.Context()
	agent := func(name string) int64 {
		id, err := e.store.CreateAgent(ctx, store.Agent{Name: name, Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 4000, SystemPrompt: "old"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	coder, reviewer, resolver, writer := agent("Coder"), agent("Reviewer"), agent("Merge Resolver"), agent("Docs Writer")
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Old", DefaultBranch: "main"})
	steps := func(bp seed.Blueprint) []store.Step {
		var out []store.Step
		for _, b := range bp.Steps {
			st := store.Step{Name: b.Name, Kind: b.Kind, PromptTemplate: b.Template, RepoAccess: b.RepoAccess}
			if b.Kind == "" {
				st.AgentID = coder
				if b.Name == "Review" {
					st.AgentID = reviewer
				}
			}
			out = append(out, st)
		}
		return out
	}
	gs := seed.GlobalWorkflows()
	bug, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Bug fix"}, steps(gs[0].Legacy[2]))
	feat, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Add feature"}, steps(gs[1].Legacy[2]))
	res, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: seed.ResolveWorkflowName}, []store.Step{
		{Name: "Resolve", AgentID: resolver, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit, PromptTemplate: `{{step "Resolve"}}`, RequiresApproval: true},
		{Name: "Merge", Kind: store.StepMerge},
	})
	docs, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: seed.DocsWorkflowName}, []store.Step{
		{Name: "Write docs", AgentID: writer, PromptTemplate: "docs {{.Input}}", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit, PromptTemplate: `{{step "Write docs"}}`},
	})
	if bug == 0 || feat == 0 || res == 0 || docs == 0 {
		t.Fatal("fixture workflows not created")
	}
	if err := e.store.SetTicketTriggers(ctx, pid, map[string]int64{"bug": bug, "feature": feat}); err != nil {
		t.Fatal(err)
	}

	start := func() int {
		if _, err := seed.Install(ctx, e.store); err != nil {
			t.Fatal(err)
		}
		n, err := e.srv.syncGlobalWorkflows(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	start()
	wfs, _ := e.store.ListWorkflows(ctx, pid)
	if len(wfs) != 2 {
		t.Fatalf("listed workflows: %+v", wfs)
	}
	g, _ := e.store.GlobalWorkflow(ctx, pid, store.GlobalBugFix)
	f, _ := e.store.GlobalWorkflow(ctx, pid, store.GlobalFeature)
	if g.ID != bug || f.ID != feat || g.Name != "Quick bug fix" || f.Name != "Quick feature" {
		t.Fatalf("globals: %+v / %+v", g, f)
	}
	trig, _ := e.store.TicketTriggers(ctx, pid)
	if trig["bug"].WorkflowID != bug || trig["feature"].WorkflowID != feat {
		t.Fatalf("triggers: %+v", trig)
	}
	for key, id := range map[string]int64{store.GlobalResolve: res, store.GlobalDocs: docs} {
		w, err := e.store.GlobalWorkflow(ctx, pid, key)
		if err != nil || w.ID != id || !w.IsInternal() {
			t.Fatalf("%s: %+v %v", key, w, err)
		}
		st, _ := e.store.ListSteps(ctx, id)
		if st[0].Builtin != key || st[0].AgentID != 0 {
			t.Fatalf("%s step: %+v", key, st[0])
		}
	}
	agents, _ := e.store.ListAgents(ctx)
	for _, a := range agents {
		if !a.IsBuiltin() {
			t.Errorf("old agent left: %s", a.Name)
		}
	}
	if len(agents) != 2 {
		t.Fatalf("agents: %d", len(agents))
	}
	if n := start(); n != 0 {
		t.Fatalf("second start changed %d rows", n)
	}
}

// TestGlobalWorkflowLocked checks that global workflows cannot be deleted
// or have their steps, variables or name changed over HTTP, only their
// spend cap; and that a clone is editable.
func TestGlobalWorkflowLocked(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	if rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project: %d", rec.Code)
	}
	projects, _ := e.store.ListProjects(ctx)
	pid := projects[0].ID
	g, err := e.store.GlobalWorkflow(ctx, pid, store.GlobalBugFix)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := e.store.ListSteps(ctx, g.ID)
	base := "/workflows/" + itoa(g.ID)
	for _, path := range []string{base + "/delete", base + "/steps", base + "/steps/" + itoa(steps[0].ID),
		base + "/steps/" + itoa(steps[0].ID) + "/delete", base + "/steps/" + itoa(steps[0].ID) + "/move?dir=down", base + "/variables"} {
		rec := a.post(path, url.Values{"name": {"x"}, "kind": {"merge"}})
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	if after, _ := e.store.ListSteps(ctx, g.ID); !sameSteps(after, steps) {
		t.Fatal("steps changed")
	}
	if rec := a.post(base, url.Values{"name": {"Hacked"}, "project_id": {"0"}, "cost_cap": {"3"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	if w, _ := e.store.GetWorkflow(ctx, g.ID); w.Name != "Quick bug fix" || w.CostCapUSD != 3 {
		t.Fatalf("after save: %+v", w)
	}
	page := a.get(base).Body.String()
	if !strings.Contains(page, "built-in") || strings.Contains(page, base+"/delete") || strings.Contains(page, "Add a step") {
		t.Fatal("page offers editing a global workflow")
	}
	if rec := a.post(base+"/clone", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("clone: %d", rec.Code)
	}
}

// TestGlobalWorkflowDisable checks that disabling a global workflow for a
// project stops manual runs, webhooks and ticket triggers, and that it can
// be enabled again.
func TestGlobalWorkflowDisable(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	if rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project: %d", rec.Code)
	}
	projects, _ := e.store.ListProjects(ctx)
	pid := projects[0].ID
	g, _ := e.store.GlobalWorkflow(ctx, pid, store.GlobalBugFix)
	base := "/workflows/" + itoa(g.ID)
	if err := e.store.SetWebhookEnabled(ctx, g.ID, true); err != nil {
		t.Fatal(err)
	}
	if rec := a.post(base+"/toggle", url.Values{"disabled": {"true"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("disable: %d", rec.Code)
	}
	if w, _ := e.store.GetWorkflow(ctx, g.ID); !w.Disabled {
		t.Fatal("not disabled")
	}
	if rec := a.post(base+"/runs", url.Values{"input": {"x"}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != base {
		t.Fatalf("manual run: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec := e.do(hookReq("/hooks/workflows/"+itoa(g.ID), `{"input":"x"}`, map[string]string{"Content-Type": "application/json", "X-AgentFlow-Token": g.WebhookToken}))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "disabled") {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body)
	}
	if rec := a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "project": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create user: %d", rec.Code)
	}
	u := e.userLogin("alice", userPassword)
	if rec := u.post("/portal/tickets", url.Values{"project_id": {itoa(pid)}, "title": {"Broken"},
		"body": {"500"}, "type": {"bug"}, "priority": {"high"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("submit: %d", rec.Code)
	}
	if runs, _ := e.store.ListRuns(ctx, store.RunFilter{}); len(runs) != 0 {
		t.Fatalf("runs started: %+v", runs)
	}
	r, err := e.srv.resolveWorkflow(ctx, pid)
	if err != nil || !r.IsInternal() {
		t.Fatalf("resolve workflow while Quick bug fix is off: %+v %v", r, err)
	}
	if err := e.store.SetWorkflowDisabled(ctx, r.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.resolveWorkflow(ctx, pid); err != store.ErrWorkflowDisabled {
		t.Fatalf("disabled resolver: %v", err)
	}
	if rec := a.post("/workflows/"+itoa(r.ID)+"/clone", nil); rec.Code != http.StatusConflict {
		t.Fatalf("clone internal: %d", rec.Code)
	}
	if rec := a.get("/workflows/" + itoa(r.ID) + "/export"); rec.Code != http.StatusConflict {
		t.Fatalf("export internal: %d", rec.Code)
	}

	// Ordinary workflows have no toggle; enabling again allows runs.
	own, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Mine"}, nil)
	if rec := a.post("/workflows/"+itoa(own)+"/toggle", url.Values{"disabled": {"true"}}); rec.Code != http.StatusConflict {
		t.Fatalf("toggle ordinary: %d", rec.Code)
	}
	if rec := a.post(base+"/toggle", url.Values{"disabled": {"false"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("enable: %d", rec.Code)
	}
	if rec := a.post(base+"/runs", url.Values{"input": {"x"}}); !strings.HasPrefix(rec.Header().Get("Location"), "/runs/") {
		t.Fatalf("run after enabling: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

// TestWorkflowsBuiltinFilter covers issue #137: /workflows shows built-in
// workflows by default (the box ticked) and hides them with builtin=0, which
// is what the form sends when the box is unticked.
func TestWorkflowsBuiltinFilter(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	if rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create project: %d", rec.Code)
	}
	projects, _ := e.store.ListProjects(t.Context())
	pid := projects[0].ID
	g, err := e.store.GlobalWorkflow(t.Context(), pid, store.GlobalBugFix)
	if err != nil {
		t.Fatal(err)
	}
	own, err := e.store.CreateWorkflow(t.Context(), store.Workflow{ProjectID: pid, Name: "Own pipeline"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	link := func(id int64) string { return `href="/workflows/` + itoa(id) + `"` }

	for _, q := range []string{"", "?builtin=1&builtin=0"} { // first visit, box ticked
		body := a.get("/workflows" + q).Body.String()
		if !strings.Contains(body, link(g.ID)) || !strings.Contains(body, link(own)) {
			t.Errorf("%q: built-in or own workflow missing", q)
		}
		if !strings.Contains(body, `name="builtin" value="1" checked`) {
			t.Errorf("%q: box not ticked", q)
		}
	}
	body := a.get("/workflows?builtin=0").Body.String() // box unticked
	if strings.Contains(body, link(g.ID)) || !strings.Contains(body, link(own)) {
		t.Error("builtin=0 does not hide only the built-in workflows")
	}
	if strings.Contains(body, `name="builtin" value="1" checked`) || !strings.Contains(body, "hidden)") {
		t.Error("unticked box or hidden count not shown")
	}
}
