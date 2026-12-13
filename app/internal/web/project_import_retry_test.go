package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/deploy"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// TestImportChangeAndRetry covers issue #186: after a run whose tests
// failed, Change and try again brings back the confirm form with the last
// values, the planned changes can be edited, the next run starts over or
// from the last run's work as picked, and Ignore if tests fail lets a
// verification pass on its dev deployment.
func TestImportChangeAndRetry(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	n, _ := e.store.CreateNode(ctx, store.NodeSettings{Name: "dev-1", Role: store.NodeDev, Docker: true, Firewall: true}, "tok-dev-1")
	if _, err := e.store.EnrollNode(ctx, store.Enrollment{Token: "tok-dev-1", PublicKey: nodeproto.EncodePublicKey(pub), Hostname: "dev-1", IP: "10.0.0.20", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.ApproveNode(ctx, n.ID, nodeproto.EncodePublicKey(pub)); err != nil {
		t.Fatal(err)
	}
	nodes := &importTestNodes{webNodes: &webNodes{s: e.srv}, exits: []string{"1", "1", "1"}}
	e.srv.deployer.Nodes = nodes
	e.srv.deployer.Poll = time.Millisecond
	e.srv.deployer.VerifyWait = 20 * time.Millisecond
	e.srv.deployer.HTTP = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})}
	e.startEngine()

	var mu sync.Mutex
	var prompts []string
	var verified []llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		switch {
		case req.Model.ID == deploy.ReviewModel:
			return reviewReply(`{"summary":"Sound.","findings":[]}`)(ctx, req)
		case req.RunTool != nil && strings.Contains(req.System, "You import an existing software project"):
			mu.Lock()
			prompts = append(prompts, req.Prompt)
			mu.Unlock()
			req.RunTool(ctx, llm.ToolCall{Name: repotools.WriteFile, Input: json.RawMessage(`{"path":"Dockerfile","content":"FROM golang:1.27 AS build\n"}`)})
			r := req.RunTool(ctx, llm.ToolCall{Name: profile.VerifyTool, Input: json.RawMessage(`{}`)})
			mu.Lock()
			verified = append(verified, r)
			mu.Unlock()
			return llm.Result{Text: "Report: the tests still fail.", StopReason: "end_turn"}, nil
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}

	rec := a.post("/projects/import", url.Values{"repo_url": {"https://git.example.invalid" + docsRepo(t)}, "name": {"Book"}})
	page := rec.Header().Get("Location")
	ps, _ := e.store.ListProjects(ctx)
	p := ps[0]
	imp, _ := e.store.GetImport(ctx, p.ID)
	imp.Plan, imp.Phase, imp.Rounds = importTestPlan(`[]`), store.ImportReady, 1
	if err := e.store.SaveImport(ctx, imp); err != nil {
		t.Fatal(err)
	}
	body := a.get(page).Body.String()
	if !strings.Contains(body, "Add a Dockerfile\nAdd /healthz</textarea>") || strings.Contains(body, `name="start_from"`) || !strings.Contains(body, `name="ignore_tests"`) {
		t.Fatalf("first confirm form:\n%s", body)
	}

	// Run 1: the tests fail, nothing is deployed, nothing is mergeable.
	start := url.Values{"dev_node": {itoa(n.ID)}, "dev_port": {"8081"}, "prod_port": {"80"}, "containers": {"claude"}, "app_port": {"8080"},
		"test_command": {"go test ./..."}, "health_path": {"/healthz"}, "test_containers": {"on"}, "rework": {"Add a Dockerfile\nAdd /healthz"}, "confirm": {"yes"}}
	if rec := a.post(page+"/start", start); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	imp, _ = e.store.GetImport(ctx, p.ID)
	run1 := imp.RunID
	e.waitRun(run1, store.RunSucceeded)
	e.waitGit(run1)
	body = a.get(page).Body.String()
	if !strings.Contains(body, "last verification failed") || !strings.Contains(body, "Change and try again") {
		t.Fatalf("review after failing tests:\n%s", body)
	}

	// Change and try again needs confirmation, then shows the last values.
	if rec := a.post(page+"/edit", url.Values{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed edit: %d", rec.Code)
	}
	if rec := a.post(page+"/edit", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("edit: %d", rec.Code)
	}
	if imp, _ = e.store.GetImport(ctx, p.ID); imp.Phase != store.ImportReady || imp.RunID != run1 {
		t.Fatalf("after edit: %+v", imp)
	}
	body = a.get(page).Body.String()
	for _, want := range []string{`value="8081"`, "go test ./...</textarea>", `name="start_from" value="last" checked`, "Start again", "run #" + itoa(run1)} {
		if !strings.Contains(body, want) {
			t.Errorf("retry form lacks %q", want)
		}
	}

	// Run 2 starts over with an edited plan and failing tests ignored.
	start.Set("rework", "Add a Dockerfile\n- Listen on PORT 9090\n\n")
	start.Set("ignore_tests", "on")
	start.Set("start_from", "fresh")
	if rec := a.post(page+"/start", start); rec.Code != http.StatusSeeOther {
		t.Fatalf("restart: %d %s", rec.Code, rec.Body)
	}
	imp, _ = e.store.GetImport(ctx, p.ID)
	run2 := imp.RunID
	if run2 == run1 || !imp.IgnoreTests {
		t.Fatalf("after restart: %+v", imp)
	}
	if plan, _ := parseImportPlan(imp.Plan); strings.Join(plan.Rework, "|") != "Add a Dockerfile|Listen on PORT 9090" {
		t.Fatalf("rework = %q", plan.Rework)
	}
	e.waitRun(run2, store.RunSucceeded)
	e.waitGit(run2)
	r1, _ := e.store.GetRun(ctx, run1)
	if r, _ := e.store.GetRun(ctx, run2); r.RepoBase != r1.RepoBase {
		t.Fatalf("a fresh start has base %q, want the first run's %q", r.RepoBase, r1.RepoBase)
	}
	if pr := prompts[1]; !strings.Contains(pr, "- Listen on PORT 9090") || strings.Contains(pr, "- Add /healthz") ||
		!strings.Contains(pr, "ignore failing tests") || strings.Contains(pr, "## Previous run") {
		t.Fatalf("run 2 input:\n%s", pr)
	}
	vs, _ := e.store.ImportVerifications(ctx, p.ID, 10)
	if v := vs[0]; v.RunID != run2 || v.Tests != store.TestsFailed || v.DeploymentID == 0 || !v.Passed || !strings.Contains(verified[1].Content, "Verdict: PASSED") {
		t.Fatalf("ignored tests: %+v\n%s", v, verified[1].Content)
	}
	body = a.get(page).Body.String()
	if !strings.Contains(body, "Approve and merge into") || !strings.Contains(body, "ignored as the administrator chose") {
		t.Fatalf("review after ignored tests:\n%s", body)
	}

	// Run 3 continues from run 2's work, with its report.
	a.post(page+"/edit", url.Values{"confirm": {"yes"}})
	start.Set("start_from", "last")
	if rec := a.post(page+"/start", start); rec.Code != http.StatusSeeOther {
		t.Fatalf("continue start: %d %s", rec.Code, rec.Body)
	}
	imp, _ = e.store.GetImport(ctx, p.ID)
	tip, _ := e.srv.repos.Manager().DefaultTip(p.ID, gitrepo.RunBranch(run2))
	if r, _ := e.store.GetRun(ctx, imp.RunID); tip == "" || r.RepoBase != tip {
		t.Fatalf("run 3 base %q, want run 2's tip %q", r.RepoBase, tip)
	}
	e.waitRun(imp.RunID, store.RunSucceeded)
	e.waitGit(imp.RunID)
	if pr := prompts[2]; !strings.Contains(pr, "## Previous run") || !strings.Contains(pr, "the tests still fail") {
		t.Fatalf("run 3 input:\n%s", pr)
	}

	// Edit is refused outside the review phase.
	a.post(page+"/merge", url.Values{"confirm": {"yes"}})
	a.post(page+"/edit", url.Values{"confirm": {"yes"}})
	if imp, _ = e.store.GetImport(ctx, p.ID); imp.Phase != store.ImportMerged {
		t.Fatalf("edit after merge moved the phase to %s", imp.Phase)
	}
}
