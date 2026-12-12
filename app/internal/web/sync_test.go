package web

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"copperforge/internal/config"
	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// syncRemote is a bare remote served over https:// plus a working clone that
// pushes to it, as a person working outside Copperforge would (issue #141).
type syncRemote struct {
	t    *testing.T
	URL  string
	bare string
	work *git.Repository
	dir  string
}

func newSyncRemote(t *testing.T) *syncRemote {
	t.Helper()
	serveGitOverHTTPS(t)
	bare := filepath.Join(t.TempDir(), "shop.git")
	src := "https://git.example.invalid" + docsRepo(t)
	if _, err := git.PlainClone(bare, true, &git.CloneOptions{URL: src}); err != nil {
		t.Fatal(err)
	}
	r := &syncRemote{t: t, URL: "https://git.example.invalid" + bare, bare: bare, dir: t.TempDir()}
	work, err := git.PlainClone(r.dir, false, &git.CloneOptions{URL: r.URL})
	if err != nil {
		t.Fatal(err)
	}
	r.work = work
	return r
}

// push commits a file on top of the working clone's HEAD and pushes it to
// branch on the remote; it returns the commit.
func (r *syncRemote) push(branch, name, content string) string {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		r.t.Fatal(err)
	}
	wt, _ := r.work.Worktree()
	if _, err := wt.Add(name); err != nil {
		r.t.Fatal(err)
	}
	sig := &object.Signature{Name: "Outside", Email: "outside@example.com", When: time.Now()}
	h, err := wt.Commit("outside "+name, &git.CommitOptions{Author: sig, Committer: sig})
	if err != nil {
		r.t.Fatal(err)
	}
	spec := "refs/heads/master:refs/heads/" + branch // the clone works on master
	if err := r.work.Push(&git.PushOptions{RemoteName: "origin", RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(spec)}}); err != nil {
		r.t.Fatal(err)
	}
	return h.String()
}

// tip is the remote's branch tip ("" when it has none).
func (r *syncRemote) tip(branch string) string {
	repo, err := git.PlainOpen(r.bare)
	if err != nil {
		r.t.Fatal(err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return ""
	}
	return ref.Hash().String()
}

func pushEvent(ref, after string) string {
	return `{"ref":"` + ref + `","after":"` + after + `"}`
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAutoSync covers issue #141: the push webhook's authentication and
// switch, pulling an outside push into dev, pulling and deploying an outside
// push to prod without a review, the automatic push after a merge and its
// webhook echo, which neither deploys nor triggers workflow runs.
func TestAutoSync(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	rem := newSyncRemote(t)
	pid, err := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "master", RepoURL: rem.URL})
	if err != nil {
		t.Fatal(err)
	}
	id := itoa(pid)
	hook := "/hooks/projects/" + id + "/push"

	// No secret yet: even an empty bearer token is refused.
	if rec := e.do(hookReq(hook, `{}`, map[string]string{"Authorization": "Bearer "})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty secret: %d", rec.Code)
	}
	// The switch needs pushing allowed.
	if f := flashOf(a.post("/projects/"+id+"/sync/toggle", nil)); !strings.Contains(f, "Allow pushing") {
		t.Fatalf("turned on without Allow pushing: %q", f)
	}
	p, _ := e.store.GetProject(ctx, pid)
	if p.AutoSync {
		t.Fatal("auto sync on without Allow pushing")
	}
	p.GitPush = true
	if err := e.store.UpdateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	if f := flashOf(a.post("/projects/"+id+"/sync/toggle", nil)); !strings.Contains(f, "turned on") {
		t.Fatalf("toggle on: %q", f)
	}
	tok, _ := e.store.ProjectSyncToken(ctx, pid)
	if tok == "" {
		t.Fatal("no secret after turning sync on")
	}
	if body := a.get("/projects/" + id + "/git").Body.String(); !strings.Contains(body, hook) || !strings.Contains(body, tok) {
		t.Fatal("Git tab lacks the push webhook URL or secret")
	}
	if rec := e.do(hookReq(hook, `{}`, map[string]string{"X-Gitea-Signature": sign("wrong", "{}")})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong signature: %d", rec.Code)
	}
	signed := func(body string) map[string]string {
		return map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(tok, body), "Content-Type": "application/json"}
	}

	// Deployments with a prod node; the security review must not be asked.
	if rec := a.post("/settings/deployments", url.Values{"enabled": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("global switch: %d", rec.Code)
	}
	prod, _ := approvedNode(t, e, "prod-1", store.NodeProd)
	if rec := a.post("/projects/"+id+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "kind": {"static_docker"},
		"prod_node": {itoa(prod)}, "deploy_dir": {"shop"}, "block_on": {"medium"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy settings: %d %s", rec.Code, rec.Body)
	}
	nodes := &webNodes{s: e.srv}
	e.srv.deployer.Nodes = nodes
	e.srv.deployer.Poll = time.Millisecond
	e.fake.Respond = reviewReply(`{"summary":"Sound.","findings":[]}`)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID = dev
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	latest := func(env string) store.Deployment {
		var d store.Deployment
		waitFor(t, env+" deployment", func() bool {
			list, _ := e.store.ListDeployments(ctx, pid, 20)
			for _, x := range list {
				if x.Env == env {
					d = x
					return true
				}
			}
			return false
		})
		return e.waitDeployment(d.ID)
	}

	// An outside push to dev is pulled into Copperforge's master.
	devCommit := rem.push("master", "compose.yaml", "services: {}\n")
	body := pushEvent("refs/heads/master", devCommit)
	if rec := e.do(hookReq(hook, body, signed(body))); rec.Code != http.StatusAccepted {
		t.Fatalf("dev push hook: %d %s", rec.Code, rec.Body)
	}
	m := e.srv.repos.Manager()
	waitFor(t, "master pulled", func() bool { tip, _ := m.DefaultTip(pid, "master"); return tip == devCommit })
	if d := latest(store.EnvDev); d.Trigger != store.TriggerPull || d.Commit != devCommit || d.ReviewStatus != store.ReviewSkipped || d.Status != store.DeploySucceeded {
		t.Fatalf("pulled dev deployment: %+v", d)
	}
	e.srv.chatWG.Wait()

	// An outside push to prod is pulled and deployed, the review skipped.
	prodCommit := rem.push("prod", "release.txt", "v1\n")
	body = pushEvent("refs/heads/prod", prodCommit)
	if rec := e.do(hookReq(hook, body, signed(body))); rec.Code != http.StatusAccepted {
		t.Fatalf("prod push hook: %d", rec.Code)
	}
	d := latest(store.EnvProd)
	if d.Env != store.EnvProd || d.Trigger != store.TriggerPull || d.Commit != prodCommit ||
		d.ReviewStatus != store.ReviewSkipped || d.Status != store.DeploySucceeded || len(e.fake.Calls()) != 0 {
		t.Fatalf("pulled prod deployment: %+v (review calls %d)", d, len(e.fake.Calls()))
	}

	e.srv.chatWG.Wait()

	// A prod push while another deployment runs waits for it (prod_wanted).
	blocker, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: prodCommit, Branch: "prod",
		Env: store.EnvProd, Trigger: store.TriggerManual, NodeID: prod})
	if err != nil {
		t.Fatal(err)
	}
	second := rem.push("prod", "release.txt", "v2\n")
	p, _ = e.store.GetProject(ctx, pid)
	cfg, _ = e.store.GetDeployConfig(ctx, pid)
	e.srv.pullProd(ctx, p, cfg)
	if cfg, _ = e.store.GetDeployConfig(ctx, pid); !cfg.ProdWanted {
		t.Fatal("busy prod deployment did not leave prod_wanted")
	}
	if err := e.store.FinishDeployment(ctx, blocker, store.DeployFailed, "test", ""); err != nil {
		t.Fatal(err)
	}
	e.srv.startWantedProdDeploy(ctx, pid)
	if d := latest(store.EnvProd); d.Commit != second || d.Trigger != store.TriggerPull || d.Status != store.DeploySucceeded {
		t.Fatalf("waiting prod deployment: %+v", d)
	}
	if cfg, _ = e.store.GetDeployConfig(ctx, pid); cfg.ProdWanted {
		t.Fatal("prod_wanted not cleared")
	}
	e.srv.chatWG.Wait()

	// A push to another branch, and other events, are ignored.
	body = pushEvent("refs/heads/feature", devCommit)
	if rec := e.do(hookReq(hook, body, signed(body))); !strings.Contains(rec.Body.String(), "ignored") {
		t.Fatalf("other branch: %s", rec.Body)
	}

	// A merge inside Copperforge is pushed automatically.
	_, gp, err := e.srv.repos.LoadProject(ctx, pid)
	if err != nil {
		t.Fatal(err)
	}
	base, err := m.Resolve(ctx, gp, "agentflow/run-1", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.CommitChanges(ctx, gp, "agentflow/run-1", base.Commit, []gitrepo.Change{{Path: "app.txt", Content: []byte("x\n")}}, "add app"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.MergeBranch(ctx, gp, "agentflow/run-1", ""); err != nil {
		t.Fatal(err)
	}
	merged, _ := m.DefaultTip(pid, "master")
	if note := e.srv.afterMerge(store.WithActor(ctx, store.Actor{Name: store.BuiltinAdminName}), pid, "run #1", "agentflow/run-1"); !strings.Contains(note, "automatic sync") {
		t.Fatalf("after-merge note %q", note)
	}
	waitFor(t, "automatic push", func() bool { return rem.tip("master") == merged })
	e.srv.chatWG.Wait()

	// Its webhook echo pulls nothing and deploys nothing ...
	before, _ := e.store.ListDeployments(ctx, pid, 10)
	body = pushEvent("refs/heads/master", merged)
	if rec := e.do(hookReq(hook, body, signed(body))); rec.Code != http.StatusAccepted {
		t.Fatalf("echo: %d", rec.Code)
	}
	e.srv.chatWG.Wait()
	if after, _ := e.store.ListDeployments(ctx, pid, 10); len(after) != len(before) {
		t.Fatalf("echo deployed: %d -> %d", len(before), len(after))
	}
	// ... and does not start a workflow's webhook run.
	wfID, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "On push"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.store.SetWebhookEnabled(ctx, wfID, true)
	wf, _ := e.store.GetWorkflow(ctx, wfID)
	wbody := `{"ref":"refs/heads/master","after":"` + merged + `","commits":[{"message":"x"}]}`
	rec := e.do(hookReq("/hooks/workflows/"+itoa(wf.ID), wbody,
		map[string]string{"X-Forgejo-Event": "push", "X-Forgejo-Signature": sign(wf.WebhookToken, wbody)}))
	if !strings.Contains(rec.Body.String(), "automatic sync") {
		t.Fatalf("own push started a run: %d %s", rec.Code, rec.Body)
	}

	// Turned off, the hook is refused.
	a.post("/projects/"+id+"/sync/toggle", nil)
	if rec := e.do(hookReq(hook, body, signed(body))); rec.Code != http.StatusForbidden {
		t.Fatalf("sync off: %d", rec.Code)
	}
}

// TestAutoSyncPanel covers the Git tab's Automatic sync card as htmx
// swaps it: turning sync on, a new secret (the old one stops working) and
// registering the push webhook on Forgejo.
func TestAutoSyncPanel(t *testing.T) {
	e := newTestEnv(t, withPassword, func(c *config.Config) { c.BaseURL = "https://agentflow.example.com" })
	a := e.authed()
	ctx := context.Background()
	f := newFakeForgejo(t)
	setupForgejo(t, e, a, f, false)
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "trunk", RepoURL: f.srv.URL + "/acme/shop.git", GitPush: true})
	base := "/projects/" + itoa(pid) + "/sync/"

	rec := a.htmxPost(base + "toggle")
	tok, _ := e.store.ProjectSyncToken(ctx, pid)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `id="sync-panel"`) || tok == "" || !strings.Contains(body, tok) ||
		!strings.Contains(body, "Register on acme/shop") || strings.Contains(body, "<html") {
		t.Fatalf("toggle fragment: %d %s", rec.Code, body)
	}

	rec = a.htmxPost(base + "rotate")
	tok2, _ := e.store.ProjectSyncToken(ctx, pid)
	if tok2 == tok || !strings.Contains(rec.Body.String(), tok2) {
		t.Fatal("rotate kept the secret")
	}
	hook := "/hooks/projects/" + itoa(pid) + "/push"
	if rec := e.do(hookReq(hook, `{}`, map[string]string{"Authorization": "Bearer " + tok})); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old secret after rotate: %d", rec.Code)
	}
	if rec := e.do(hookReq(hook, `{}`, map[string]string{"X-Gitea-Event": "ping", "Authorization": "Bearer " + tok2})); !strings.Contains(rec.Body.String(), "pong") {
		t.Fatalf("ping: %s", rec.Body)
	}

	rec = a.htmxPost(base + "forgejo")
	if !strings.Contains(rec.Body.String(), "Registered the push webhook on acme/shop") || len(f.hooks) != 1 {
		t.Fatalf("register: %s (hooks %d)", rec.Body, len(f.hooks))
	}
	cfg := f.hooks[0]["config"].(map[string]any)
	if cfg["url"] != "https://agentflow.example.com"+hook || cfg["secret"] != tok2 {
		t.Fatalf("hook: %+v", f.hooks[0])
	}
	if ev, _ := f.hooks[0]["events"].([]any); len(ev) != 1 || ev[0] != "push" {
		t.Fatalf("hook events: %v", f.hooks[0]["events"])
	}
	if rec := a.htmxPost(base + "forgejo"); !strings.Contains(rec.Body.String(), "Updated the push webhook") || len(f.hooks) != 1 {
		t.Fatalf("register again: %s", rec.Body)
	}
}
