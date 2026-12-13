package web

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

const envSecret = "s3cret-Value-1234"

// TestEnvTab: names only until the password, edits logged by name, stale
// text edits refused.
func TestEnvTab(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	tab := "/projects/" + itoa(pid) + "/env"

	if rec := a.get(tab); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Not saved in Copperforge yet") {
		t.Fatalf("empty tab: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/vars", url.Values{"name": {"API_KEY"}, "value": {envSecret}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("set: %d %s", rec.Code, rec.Body)
	}
	rec := a.get(tab)
	if body := rec.Body.String(); !strings.Contains(body, "API_KEY") || strings.Contains(body, envSecret) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("the masked tab must list the name and never the value")
	}
	if _, err := e.store.GetEnvFile(ctx, pid, store.EnvDev); err == nil {
		t.Fatal("dev got prod's file")
	}

	if rec := a.post(tab+"/prod/reveal", url.Values{"password": {"wrong"}}); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), envSecret) {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/reveal", url.Values{"password": {testPassword}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "API_KEY="+envSecret) {
		t.Fatalf("reveal: %d", rec.Code)
	}
	if body := a.get(tab).Body.String(); strings.Contains(body, envSecret) {
		t.Fatal("a plain view shows values after a reveal")
	}

	if rec := a.post(tab+"/prod", url.Values{"version": {"1"}, "content": {"# c\r\nAPI_KEY=" + envSecret + "\r\nMODE=x\r\n"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("text: %d", rec.Code)
	}
	f, _ := e.store.GetEnvFile(ctx, pid, store.EnvProd)
	if f.Content != "# c\nAPI_KEY="+envSecret+"\nMODE=x\n" || f.Version != 2 {
		t.Fatalf("%+v", f)
	}
	for _, form := range []url.Values{
		{"version": {"1"}, "content": {"MODE=stale\n"}},
		{"version": {"2"}, "content": {"MODE=x\nnot a variable\n"}},
	} {
		if rec := a.post(tab+"/prod", form); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%v: %d", form, rec.Code)
		}
	}
	if rec := a.post(tab+"/prod/vars", url.Values{"name": {"1 BAD"}, "value": {"x"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad name: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/vars/delete", url.Values{"name": {"MODE"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := a.post(tab+"/staging/vars", url.Values{"name": {"A"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown environment: %d", rec.Code)
	}

	evs, _ := e.store.ListEvents(ctx, store.EventFilter{ProjectID: pid, Limit: 100})
	var log strings.Builder
	for _, ev := range evs {
		log.WriteString(ev.Kind + " " + ev.Message + "\n")
	}
	for _, want := range []string{"added API_KEY", "added MODE", "removed MODE", "env.revealed"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("events lack %q:\n%s", want, log.String())
		}
	}
	if strings.Contains(log.String(), envSecret) {
		t.Fatal("an event holds a value")
	}
	secrets, err := e.store.KnownSecrets(ctx)
	if err != nil || !strings.Contains(strings.Join(secrets, "\n"), envSecret) {
		t.Fatalf("the diagnostics scrubber does not know the value: %v", err)
	}
}

// TestEnvEndToEnd goes through the real agent: a file made by hand is kept
// and not overwritten unseen, imported, changed and applied without a
// release, and carried by the next deployment.
func TestEnvEndToEnd(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Site", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "Dockerfile", "FROM scratch\n")
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	// The stub prints the .env it starts with, as a careless app would.
	node, home := e2eNode(t, e, a, "#!/bin/sh\necho \"docker $*\" >> "+dockerLog+"\ncase \"$*\" in *\" up \"*) cat .env 2>/dev/null ;; esac\nexit 0\n")
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"},
		"prod_node": {itoa(node)}, "block_on": {"medium"}, "skip_review": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("settings: %d", rec.Code)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployContainer, 8080, 18995, 0, false, 0))
	tab := "/projects/" + itoa(pid) + "/env"
	file := filepath.Join(home, "apps", "site", ".env")
	deployed := func(path string) store.Deployment {
		t.Helper()
		rec := a.post("/projects/"+itoa(pid)+path, url.Values{"confirm": {"yes"}})
		d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location")))
		if d.Status != store.DeploySucceeded {
			t.Fatalf("deployment: %s %s\n%s", d.Status, d.Error, d.Log)
		}
		return d
	}
	onNode := func() string { b, _ := os.ReadFile(file); return string(b) }

	deployed("/deploy/promote")
	if err := os.WriteFile(file, []byte("BY_HAND=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deployed("/deploy/run")
	if onNode() != "BY_HAND=1\n" {
		t.Fatalf("an unmanaged file was touched: %q", onNode())
	}

	rec := a.post(tab+"/prod/vars", url.Values{"name": {"API_KEY"}, "value": {envSecret}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "already has a .env") {
		t.Fatalf("first save over an unseen file: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/import", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("import: %d", rec.Code)
	}
	if f, err := e.store.GetEnvFile(ctx, pid, store.EnvProd); err != nil || f.Content != "BY_HAND=1\n" || !f.AppliedOn(node) {
		t.Fatalf("imported: %+v %v", f, err)
	}

	if rec := a.post(tab+"/prod/vars", url.Values{"name": {"API_KEY"}, "value": {envSecret}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("set: %d", rec.Code)
	}
	if onNode() != "BY_HAND=1\n" || !strings.Contains(a.get(tab).Body.String(), "Apply now") {
		t.Fatal("saving must change only the saved file")
	}
	if rec := a.post(tab+"/prod/apply", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/apply", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("apply: %d", rec.Code)
	}
	key := dumpKey(pid, store.EnvProd)
	waitUntil(t, "apply", func() bool { return !e.srv.envApplies.get(key).running })
	want := "BY_HAND=1\nAPI_KEY=" + envSecret + "\n"
	if job := e.srv.envApplies.get(key); job.err != "" || onNode() != want {
		t.Fatalf("applied: %q %q", job.err, onNode())
	}
	if f, _ := e.store.GetEnvFile(ctx, pid, store.EnvProd); !f.AppliedOn(node) {
		t.Fatalf("not marked applied: %+v", f)
	}
	if left, _ := filepath.Glob(filepath.Join(home, "apps", "*cfenv*")); len(left) != 0 {
		t.Fatalf("left on the node: %v", left)
	}

	// The file on the node was edited; the saved one wins at the next deploy.
	_ = os.WriteFile(file, []byte("DRIFT=1\n"), 0o600)
	d := deployed("/deploy/run")
	if onNode() != want {
		t.Fatalf("deployed: %q", onNode())
	}
	if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(d.Log, envSecret) || strings.Contains(string(calls), envSecret) {
		t.Fatalf("a value reached the log or a command line:\n%s", d.Log)
	}
	if !strings.Contains(d.Log, "API_KEY=[secret]") {
		t.Fatalf("the stub did not print its environment:\n%s", d.Log)
	}

	// Never while a deployment holds the project.
	if rec := a.post(tab+"/prod/vars", url.Values{"name": {"API_KEY"}, "value": {"other-Value-9876"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("set: %d", rec.Code)
	}
	if !e.srv.dbLocks.tryLock(pid) {
		t.Fatal("the project lock was not released")
	}
	rec = a.post(tab+"/prod/apply", url.Values{"confirm": {"yes"}})
	e.srv.dbLocks.unlock(pid)
	if !strings.Contains(flashOf(rec), "is running") || onNode() != want {
		t.Fatalf("applied during a deployment: %q", flashOf(rec))
	}
}
