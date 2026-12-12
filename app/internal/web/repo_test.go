package web

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"copperforge/internal/store"
)

func (a *authed) htmxPost(path string) *httptestRecorder {
	req := postForm(path, url.Values{"csrf_token": {a.csrf}})
	req.Header.Set("HX-Request", "true")
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

func (e *testEnv) waitGit(id int64) store.Run {
	e.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		r, _ := e.store.GetRun(context.Background(), id)
		if r.GitSavedAt != nil {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("run %d was never saved to the repository", id)
	return store.Run{}
}

func TestRunIsCommittedToLocalRepository(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	e.startEngine()

	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"Add a search box"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	r := e.waitGit(id)
	if r.GitBranch != "agentflow/run-"+itoa(id) || len(r.GitCommit) != 40 || r.GitPushed || r.GitError != "" {
		t.Fatalf("git fields %+v", r)
	}
	page := a.get("/runs/" + itoa(id)).Body.String()
	if !strings.Contains(page, "Saved to <code>agentflow/run-"+itoa(id)+"</code>") || strings.Contains(page, "Save to repository") {
		t.Fatal("run page should show the saved branch and no save button")
	}
	page = a.get("/projects/" + itoa(p.ID) + "/git").Body.String()
	for _, want := range []string{"Local repository (no remote)", "Run branches: 1", "project-" + itoa(p.ID) + ".git"} {
		if !strings.Contains(page, want) {
			t.Errorf("project page missing %q", want)
		}
	}

	// Saving again is idempotent and reports success.
	rec = a.htmxPost("/runs/" + itoa(id) + "/save")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("HX-Trigger"), "Saved to agentflow/run-") {
		t.Fatalf("save again: %d %v", rec.Code, rec.Header())
	}
	if r2, _ := e.store.GetRun(context.Background(), id); r2.GitCommit != r.GitCommit {
		t.Fatal("re-saving identical output created a new commit")
	}

	// Deleting the project removes its repository.
	dir := e.srv.repos.Manager().Path(p.ID)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if rec := a.post("/projects/"+itoa(p.ID)+"/delete", nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("repository survived project deletion")
	}
}

func TestProjectTokenIsWriteOnly(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()

	base := url.Values{"name": {"Shop"}, "default_branch": {"main"}, "repo_url": {"https://git.example.com/o/shop.git"}}
	with := func(kv ...string) url.Values {
		v := url.Values{}
		for k, vals := range base {
			v[k] = append([]string(nil), vals...)
		}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}

	if rec := a.post("/projects", with("repo_url", "https://bob:hunter2@git.example.com/o/r.git")); rec.Code != http.StatusUnprocessableEntity || // pragma: allowlist secret
		!strings.Contains(rec.Body.String(), "credentials in the URL") {
		t.Fatalf("password in URL accepted: %d", rec.Code)
	}
	if rec := a.post("/projects", with("repo_url", "", "git_token", "tok-secret")); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "needs a repository URL") {
		t.Fatalf("token without a repository accepted: %d", rec.Code)
	}
	if rec := a.post("/projects", with("default_branch", "bad..branch")); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid branch accepted: %d", rec.Code)
	}
	rec := a.post("/projects", with("git_token", "tok-secret", "git_push", "on", "git_username", "bot"))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	loc := rec.Header().Get("Location")
	projects, _ := e.store.ListProjects(ctx)
	p := projects[0]
	if !p.GitPush || p.GitUsername != "bot" || !p.GitTokenSet {
		t.Fatalf("project %+v", p)
	}
	for _, path := range []string{loc, loc + "/edit"} {
		body := a.get(path).Body.String()
		if strings.Contains(body, "tok-secret") {
			t.Fatalf("%s renders the token", path)
		}
	}
	if !strings.Contains(a.get(loc+"/edit").Body.String(), "a token is saved") {
		t.Fatal("edit form does not say a token is saved")
	}

	// A blank token keeps the saved one; the checkbox removes it.
	if rec := a.post(loc, with("git_push", "on")); rec.Code != http.StatusSeeOther {
		t.Fatalf("update: %d", rec.Code)
	}
	if sec, _ := e.store.GetProjectSecrets(ctx, p.ID); sec.Token != "tok-secret" {
		t.Fatal("blank token field removed the token")
	}
	if p, _ := e.store.GetProject(ctx, p.ID); !p.GitPush {
		t.Fatal("push flag lost")
	}
	// With an SSH remote the token stays for forge API reads (issue #24).
	if rec := a.post(loc, with("repo_url", "git@git.example.com:o/r.git")); rec.Code != http.StatusSeeOther {
		t.Fatalf("switching to SSH with a token saved: %d", rec.Code)
	}
	if sec, _ := e.store.GetProjectSecrets(ctx, p.ID); sec.Token != "tok-secret" {
		t.Fatal("switching to SSH removed the token")
	}
	if rec := a.post(loc, with("repo_url", "")); rec.Code != http.StatusSeeOther {
		t.Fatalf("switching to a local repository with a token saved: %d", rec.Code)
	}
	if rec := a.post(loc, with("git_token_clear", "on")); rec.Code != http.StatusSeeOther {
		t.Fatalf("clear: %d", rec.Code)
	}
	if sec, _ := e.store.GetProjectSecrets(ctx, p.ID); sec.Token != "" {
		t.Fatal("token not removed")
	}
	if p, _ := e.store.GetProject(ctx, p.ID); p.GitPush {
		t.Fatal("unticked push checkbox should turn pushing off")
	}
}

func TestSSHProjectDeployKeyAndHostKey(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}, "repo_url": {"ssh://git@git.example.com:222/o/shop.git"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create: %d", rec.Code)
	}
	loc := rec.Header().Get("Location")
	projects, _ := e.store.ListProjects(ctx)
	p := projects[0]
	sec, _ := e.store.GetProjectSecrets(ctx, p.ID)
	if !strings.HasPrefix(p.SSHPublicKey, "ssh-ed25519 ") || !strings.Contains(sec.SSHPrivateKey, "OPENSSH PRIVATE KEY") {
		t.Fatal("no deploy key generated")
	}
	page := a.get(loc + "/git").Body.String()
	// html/template escapes "+" in the base64 key, so match its ends.
	if !strings.Contains(page, "ssh-ed25519 ") || !strings.Contains(page, "agentflow-project-"+itoa(p.ID)) || strings.Contains(page, "PRIVATE KEY") {
		t.Fatal("project page must show the public key and never the private key")
	}

	rec = a.htmxPost(loc + "/repo/deploy-key")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="repo-panel"`) {
		t.Fatalf("new key: %d", rec.Code)
	}
	if p2, _ := e.store.GetProject(ctx, p.ID); p2.SSHPublicKey == p.SSHPublicKey {
		t.Fatal("deploy key not rotated")
	}

	pinned := "git.example.com:222 " + strings.Join(strings.Fields(p.SSHPublicKey)[:2], " ")
	_ = e.store.SetProjectHostKey(ctx, p.ID, pinned)
	if !strings.Contains(a.get(loc+"/git").Body.String(), "SHA256:") {
		t.Fatal("pinned host key fingerprint not shown")
	}
	if rec := a.htmxPost(loc + "/repo/forget-host-key"); rec.Code != http.StatusOK {
		t.Fatalf("forget: %d", rec.Code)
	}
	if p2, _ := e.store.GetProject(ctx, p.ID); p2.SSHHostKey != "" {
		t.Fatal("host key not cleared")
	}
}

func TestRepoCheckPreparesLocalRepository(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _ := e.store.CreateProject(context.Background(), store.Project{Name: "Shop", DefaultBranch: "main"})
	rec := a.htmxPost("/projects/" + itoa(pid) + "/repo/check")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Local repository is ready") || !strings.Contains(body, "Base: <code>main</code>") {
		t.Fatalf("check: %d %s", rec.Code, body)
	}
}

func TestWebhookIgnoresRunBranchPushes(t *testing.T) {
	_, skip := webhookInput("push", "application/json",
		[]byte(`{"ref":"refs/heads/agentflow/run-3","commits":[{"id":"abc","message":"Run #3"}],"repository":{"full_name":"o/r"}}`))
	if skip == "" {
		t.Fatal("a push to an Copperforge run branch must not start a run (it would loop)")
	}
	if _, skip := webhookInput("push", "application/json",
		[]byte(`{"ref":"refs/heads/main","commits":[{"id":"abc","message":"fix"}],"repository":{"full_name":"o/r"}}`)); skip != "" {
		t.Fatalf("normal push skipped: %s", skip)
	}
}
