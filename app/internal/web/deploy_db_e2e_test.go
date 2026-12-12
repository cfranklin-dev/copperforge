package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

// e2eDBDocker is a docker stub for the managed database scripts, with its
// state in files under STATE: "volume", "network" and "running" (the
// database container runs). pg_dump prints `seq 1 30000`.
const e2eDBDocker = `#!/bin/sh
echo "docker $*" >> LOG
st=STATE
case "$1" in
  volume) [ -e "$st/volume" ]; exit $? ;;
  network)
    case "$2" in
      inspect) [ -e "$st/network" ]; exit $? ;;
      create) touch "$st/network" ;;
      rm) rm -f "$st/network" ;;
    esac
    exit 0 ;;
  image)
    if [ "$2" = inspect ] && [ "$3" = -f ]; then echo sha256:img; fi
    exit 0 ;;
  container)
    [ -e "$st/running" ] || exit 1
    if [ "$3" = -f ]; then
      case "$4" in
        *Image*) echo "sha256:img true" ;;
        *) echo true ;;
      esac
    fi
    exit 0 ;;
  rm)
    for a in "$@"; do case "$a" in copperforge_db-*) rm -f "$st/running" ;; esac; done
    exit 0 ;;
  run)
    for a in "$@"; do case "$a" in postgres:*) touch "$st/running" "$st/volume" ;; esac; done
    exit 0 ;;
  exec)
    case "$*" in
      *pg_dump*) seq 1 30000 ;;
    esac
    exit 0 ;;
esac
exit 0
`

// TestNodeDatabaseEndToEnd runs the managed database (issue #127) through
// the real hub and agent with a docker stub: the first deployment (no
// database yet, so no pre-deploy dump) starts it with a password made on
// the node, the second dumps it first, a dump is downloaded through the
// app exec's output, and a nightly backup lands in the dumps folder.
func TestNodeDatabaseEndToEnd(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Site", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "Dockerfile", "FROM scratch\n")
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	state, dockerLog := t.TempDir(), filepath.Join(t.TempDir(), "docker.log")
	stub := strings.NewReplacer("LOG", dockerLog, "STATE", state).Replace(e2eDBDocker)
	node, home := e2eNode(t, e, a, stub)

	tab := "/projects/" + itoa(pid) + "/deploy"
	if rec := a.post(tab, url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "prod_node": {itoa(node)},
		"block_on": {"medium"}, "skip_review": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployContainer, 8080, 18996, 0, true, 18))
	rec := a.post(tab+"/promote", url.Values{"confirm": {"yes"}})
	d := e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location")))
	if d.Status != store.DeploySucceeded {
		t.Fatalf("deployment: %s %s\n%s", d.Status, d.Error, d.Log)
	}
	pgDir := filepath.Join(home, "postgres", "site")
	pw, _ := os.ReadFile(filepath.Join(pgDir, "password"))
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).Match(pw) {
		t.Fatalf("password %q", pw)
	}
	calls, _ := os.ReadFile(dockerLog)
	if strings.Contains(d.Log, string(pw)) || strings.Contains(string(calls), string(pw)) {
		t.Fatal("the password reached the deployment log or a command line")
	}
	for _, want := range []string{"No database runs on the node yet", "Generated the database password on the node", "Started PostgreSQL 18 as copperforge_db-site",
		"Services that use the database reach PostgreSQL 18 at db:5432", "Release marker matches"} {
		if !strings.Contains(d.Log, want) {
			t.Errorf("log lacks %q:\n%s", want, d.Log)
		}
	}
	if !strings.Contains(string(calls), "compose.prod.yaml up -d --remove-orphans") || !strings.Contains(string(calls), "docker network create copperforge_db-site") {
		t.Fatalf("docker calls:\n%s", calls)
	}

	// The second deployment dumps the running database first.
	rec = a.post(tab+"/run", url.Values{"confirm": {"yes"}})
	d = e.waitDeployment(deploymentIDFrom(rec.Header().Get("Location")))
	if d.Status != store.DeploySucceeded || !strings.Contains(d.Log, "Saved ~/postgres/site/dumps/predeploy-") || !strings.Contains(d.Log, "PostgreSQL 18 is running") {
		t.Fatalf("second deployment: %s %s\n%s", d.Status, d.Error, d.Log)
	}
	var want strings.Builder
	for i := 1; i <= 30000; i++ {
		fmt.Fprintf(&want, "%d\n", i)
	}
	pre, _ := filepath.Glob(filepath.Join(pgDir, "dumps", "predeploy-*.dump"))
	if len(pre) != 1 {
		t.Fatalf("pre-deploy dumps: %v", pre)
	}
	if b, _ := os.ReadFile(pre[0]); string(b) != want.String() {
		t.Fatal("the pre-deploy dump differs")
	}

	// A dump downloaded through the hub.
	if rec := a.post(tab+"/db/dump", url.Values{"env": {"prod"}, "confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("dump: %d %q", rec.Code, flashOf(rec))
	}
	waitDump(t, e, pid)
	rec = a.post(tab+"/db/download", url.Values{"env": {"prod"}})
	if rec.Code != http.StatusOK || rec.Body.String() != want.String() {
		job, _ := e.srv.dbDumps.get(pid, "prod")
		t.Fatalf("download: %d (%d bytes) %+v", rec.Code, rec.Body.Len(), job)
	}

	// The nightly backup.
	if n := e.srv.runNightlyBackups(ctx, time.Now().UTC().Truncate(24*time.Hour).Add(4*time.Hour)); n != 1 {
		t.Fatalf("nightly: %d", n)
	}
	if b, err := e.store.GetDBBackup(ctx, pid, store.EnvProd); err != nil || !b.OK() || !strings.HasPrefix(b.Detail, "Saved ~/postgres/site/dumps/nightly-") {
		t.Fatalf("nightly: %+v %v", b, err)
	}
	if n, _ := filepath.Glob(filepath.Join(pgDir, "dumps", "nightly-*.dump")); len(n) != 1 {
		t.Fatalf("nightly dumps: %v", n)
	}
}
