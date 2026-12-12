package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"copperforge/internal/backup"
	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// dbWebNodes answers the managed database's scripts (issue #127) like a
// node would, and everything else like webNodes.
type dbWebNodes struct {
	*webNodes
	dataDir string

	mu      sync.Mutex
	offline map[int64]bool
	dump    []byte
	header  string        // replaces the dump's DUMP header line
	exit    int           // the database scripts' exit code
	msg     string        // their output when they fail
	block   chan struct{} // holds a dump until closed
	execErr error         // the database scripts do not reach the node
	db      []nodeproto.AppExec
	spooled int64 // the spool file's size halfway through a dump
}

func (w *dbWebNodes) Node(ctx context.Context, id int64) (store.Node, bool, error) {
	n, ok, err := w.webNodes.Node(ctx, id)
	w.mu.Lock()
	defer w.mu.Unlock()
	return n, ok && !w.offline[id], err
}

func (w *dbWebNodes) dbExecs() []nodeproto.AppExec {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]nodeproto.AppExec(nil), w.db...)
}

func (w *dbWebNodes) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	if req.Script != deploy.DBBackupScript && req.Script != deploy.DBDumpScript {
		return w.webNodes.Exec(ctx, nodeID, req, out)
	}
	if err := req.Validate(); err != nil {
		return nodeproto.AppExecDone{}, err
	}
	w.mu.Lock()
	w.db = append(w.db, req)
	exit, msg, dump, header, block, execErr := w.exit, w.msg, w.dump, w.header, w.block, w.execErr
	w.mu.Unlock()
	if execErr != nil {
		return nodeproto.AppExecDone{}, execErr
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nodeproto.AppExecDone{}, ctx.Err()
		}
	}
	if exit != 0 {
		_, _ = io.WriteString(out, msg)
		return nodeproto.AppExecDone{ID: req.ID, Exit: exit, Output: msg}, nil
	}
	if req.Script == deploy.DBBackupScript {
		line := "Saved ~/postgres/" + req.Args[0] + "/dumps/" + req.Args[1] + "-20261201T031000Z.dump (42 bytes)\n"
		_, _ = io.WriteString(out, line)
		return nodeproto.AppExecDone{ID: req.ID, Output: line}, nil
	}
	framed := frameDump(dump)
	if header != "" {
		_, rest, _ := strings.Cut(framed, "\n")
		framed = header + "\n" + rest
	}
	half := len(framed) / 2
	for i := 0; i < len(framed); i += 1000 {
		if ctx.Err() != nil {
			return nodeproto.AppExecDone{}, ctx.Err()
		}
		_, _ = io.WriteString(out, framed[i:min(i+1000, len(framed))])
		if i <= half && half < i+1000 {
			if m, _ := filepath.Glob(filepath.Join(w.dataDir, backup.TempPrefix+"*", "dump")); len(m) == 1 {
				if fi, err := os.Stat(m[0]); err == nil {
					w.mu.Lock()
					w.spooled = fi.Size()
					w.mu.Unlock()
				}
			}
		}
	}
	return nodeproto.AppExecDone{ID: req.ID}, nil
}

// busyNodes refuses the database scripts as an agent does when the app
// already has runs going.
type busyNodes struct{ *dbWebNodes }

func (w *busyNodes) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	if req.Script == deploy.DBBackupScript || req.Script == deploy.DBDumpScript {
		return nodeproto.AppExecDone{ID: req.ID, Exit: -1, Error: "the node is busy with another run for this app; try again when it ends"}, nil
	}
	return w.dbWebNodes.Exec(ctx, nodeID, req, out)
}

// frameDump frames a dump as deploy.DBDumpScript prints it.
func frameDump(data []byte) string {
	sum := sha256.Sum256(data)
	var b strings.Builder
	fmt.Fprintf(&b, "DUMP %d %s\n", len(data), hex.EncodeToString(sum[:]))
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 0 {
		n := min(76, len(enc))
		b.WriteString("D:" + enc[:n] + "\n")
		enc = enc[n:]
	}
	b.WriteString("END\n")
	return b.String()
}

// dbProject is deployProject with the single-container type, a dev node
// and the managed database on (PostgreSQL 18).
func dbProject(t *testing.T, e *testEnv, a *authed) (pid, prod, dev int64, w *dbWebNodes) {
	t.Helper()
	pid, nodes := deployProject(t, e, a)
	cfg, _ := e.store.GetDeployConfig(context.Background(), pid)
	dev, _ = approvedNode(t, e, "dev-1", store.NodeDev)
	rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"},
		"prod_node": {itoa(cfg.ProdNodeID)}, "dev_node": {itoa(dev)}, "deploy_dir": {"shop"}, "block_on": {"medium"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployContainer, 8080, cfg.StaticPort, 0, true, 18))
	w = &dbWebNodes{webNodes: nodes, dataDir: e.srv.cfg.DataDir, dump: []byte("PGDMP")}
	e.srv.deployer.Nodes = w
	return pid, cfg.ProdNodeID, dev, w
}

// setTemplate saves a project's container template in the store (no
// commit: deployments carry the compiled files).
func setTemplate(t *testing.T, e *testEnv, pid int64, tmpl compose.Template) {
	t.Helper()
	if _, err := e.store.SaveContainerTemplate(context.Background(), pid, tmpl); err != nil {
		t.Fatal(err)
	}
}

func eventKinds(t *testing.T, e *testEnv, pid int64) string {
	t.Helper()
	evs, err := e.store.ListEvents(context.Background(), store.EventFilter{ProjectID: pid, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, ev := range evs {
		b.WriteString(ev.Kind + ": " + ev.Message + "\n")
	}
	return b.String()
}

// TestDockerDatabase covers the managed database on the Docker tab
// (issues #127, #143): no Database card without it, a version that is not
// offered refused, turning it on syncs the deployment settings and shows
// the Database card, turning it off keeps the version, and the Deploy
// form never changes it.
func TestDockerDatabase(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	prod := itoa(cfg.ProdNodeID)
	tab := "/projects/" + itoa(pid) + "/deploy"
	storage := "/projects/" + itoa(pid) + "/docker/storage"
	if body := a.get(tab).Body.String(); strings.Contains(body, `name="database"`) || strings.Contains(body, `id="deploy-database"`) {
		t.Fatal("database fields on the Deploy tab")
	}
	if rec := a.post(storage, url.Values{"postgres": {"15"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "Choose a PostgreSQL version from the list.") {
		t.Fatalf("version 15: %d", rec.Code)
	}
	if rec := a.post(storage, url.Values{"postgres": {"18"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("on: %d %s", rec.Code, rec.Body)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); !c.DatabaseOn() || c.DBMajor != 18 {
		t.Fatalf("saved: %+v", c)
	}
	body := a.get(tab).Body.String()
	for _, want := range []string{`id="deploy-database"`, "PostgreSQL 18", ">prod</td>", `action="/projects/` + itoa(pid) + `/deploy/db/dump"`, "none yet"} {
		if !strings.Contains(body, want) {
			t.Errorf("tab lacks %q", want)
		}
	}
	// The Deploy form keeps it, whatever is posted.
	if rec := a.post(tab, url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "prod_node": {prod}, "deploy_dir": {"shop"}, "block_on": {"medium"},
		"db_form": {"1"}, "db_major": {"16"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("deploy save: %d %s", rec.Code, rec.Body)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); !c.DatabaseOn() || c.DBMajor != 18 {
		t.Fatalf("the Deploy form changed the database: %+v", c)
	}
	// Off: the version is kept.
	if rec := a.post(storage, url.Values{"postgres": {"0"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("off: %d %s", rec.Code, rec.Body)
	}
	if c, _ := e.store.GetDeployConfig(ctx, pid); c.Database || c.DBMajor != 18 {
		t.Fatalf("off: %+v", c)
	}
}

// waitDump waits until no dump of the project is being made.
func waitDump(t *testing.T, e *testEnv, pid int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for e.srv.dbDumps.running(pid) {
		if time.Now().After(deadline) {
			t.Fatal("the dump is still running")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// spools lists the dump spool directories in the data directory.
func spools(e *testEnv) []string {
	m, _ := filepath.Glob(filepath.Join(e.srv.cfg.DataDir, backup.TempPrefix+"*"))
	return m
}

// TestDatabaseDumpDownload covers downloading a dump: confirmed, CSRF
// protected and admin-only; made in the background with the tab polling
// (204 while it runs); streamed into a spool file in the data directory
// as it arrives; downloaded once with a plain form and then removed;
// logged; and its failures (pg_dump, no database, too large, a node that
// is not connected, no node for the environment).
func TestDatabaseDumpDownload(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, prod, _, nodes := dbProject(t, e, a)
	tab := "/projects/" + itoa(pid) + "/deploy"
	start := tab + "/db/dump"

	if rec := a.post(start, url.Values{"env": {"prod"}}); rec.Code != http.StatusBadRequest || len(nodes.dbExecs()) != 0 {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	req := postForm(start, url.Values{"env": {"prod"}, "confirm": {"yes"}})
	req.AddCookie(a.cookie)
	if rec := e.do(req); rec.Code != http.StatusForbidden || len(nodes.dbExecs()) != 0 {
		t.Fatalf("without the CSRF token: %d", rec.Code)
	}
	if rec := a.post("/users", url.Values{"username": {"alice"}, "password": {userPassword}, "projects": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("user: %d %s", rec.Code, rec.Body)
	}
	u := e.userLogin("alice", userPassword)
	for _, path := range []string{start, tab + "/db/download"} {
		if rec := u.post(path, url.Values{"env": {"prod"}, "confirm": {"yes"}}); rec.Code != http.StatusForbidden {
			t.Fatalf("portal user %s: %d", path, rec.Code)
		}
	}
	if rec := a.post(start, url.Values{"env": {"staging"}, "confirm": {"yes"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad env: %d", rec.Code)
	}

	// A dump large enough to arrive in many pieces.
	dump := make([]byte, 300<<10)
	for i := range dump {
		dump[i] = byte(i*7 + i/251)
	}
	nodes.mu.Lock()
	nodes.dump, nodes.block = dump, make(chan struct{})
	nodes.mu.Unlock()
	rec := a.post(start, url.Values{"env": {"prod"}, "confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "ok|Making a dump of the prod database on prod-1") {
		t.Fatalf("start: %d %q", rec.Code, flashOf(rec))
	}
	if f := flashOf(a.post(start, url.Values{"env": {"prod"}, "confirm": {"yes"}})); !strings.Contains(f, "already being made") {
		t.Fatalf("second start: %q", f)
	}
	if rec := a.htmxGet(start); rec.Code != http.StatusNoContent {
		t.Fatalf("poll while running: %d", rec.Code)
	}
	if body := a.get(tab).Body.String(); !strings.Contains(body, `hx-get="/projects/`+itoa(pid)+`/deploy/db/dump" hx-trigger="every 2s"`) || !strings.Contains(body, "Making a dump") {
		t.Fatal("the tab does not poll a running dump")
	}
	close(nodes.block)
	waitDump(t, e, pid)
	execs := nodes.dbExecs()
	if len(execs) != 1 || execs[0].Script != deploy.DBDumpScript || strings.Join(execs[0].Args, " ") != "shop" || execs[0].Dir != "" || execs[0].Capture {
		t.Fatalf("exec: %+v", execs)
	}
	if nodes.spooled <= 0 || nodes.spooled >= int64(len(dump)) {
		t.Fatalf("the dump was not written to disk as it arrived: %d of %d bytes halfway", nodes.spooled, len(dump))
	}
	rec = a.htmxGet(start)
	body := rec.Body.String()
	form := `<form method="post" action="/projects/` + itoa(pid) + `/deploy/db/download" hx-boost="false">
          <input type="hidden" name="csrf_token" value="` + a.csrf + `">
          <input type="hidden" name="env" value="prod">`
	if rec.Code != http.StatusOK || !strings.Contains(body, form) || !strings.Contains(body, "Download dump (300 KiB)") {
		t.Fatalf("ready: %d\n%s", rec.Code, body)
	}
	if len(spools(e)) != 1 {
		t.Fatalf("spools: %v", spools(e))
	}
	rec = a.post(tab+"/db/download", url.Values{"env": {"prod"}})
	if rec.Code != http.StatusOK || rec.Body.Len() != len(dump) || rec.Body.String() != string(dump) || rec.Header().Get("Content-Length") != itoa(int64(len(dump))) ||
		!strings.HasPrefix(rec.Header().Get("Content-Disposition"), `attachment; filename="shop-prod-`) || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("download: %d %v (%d bytes)", rec.Code, rec.Header(), rec.Body.Len())
	}
	if len(spools(e)) != 0 {
		t.Fatalf("the spool stayed: %v", spools(e))
	}
	if f := flashOf(a.post(tab+"/db/download", url.Values{"env": {"prod"}})); !strings.Contains(f, "No dump of that database is waiting") {
		t.Fatalf("second download: %q", f)
	}
	evs := eventKinds(t, e, pid)
	for _, want := range []string{"deploy.db_dump: A dump of the prod database on node prod-1 was requested", "deploy.db_dump_downloaded: Downloaded a dump of the prod database made on node prod-1 (300 KiB)"} {
		if !strings.Contains(evs, want) {
			t.Errorf("events lack %q:\n%s", want, evs)
		}
	}

	fail := func(name, want string) {
		t.Helper()
		if rec := a.post(start, url.Values{"env": {"prod"}, "confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d %q", name, rec.Code, flashOf(rec))
		}
		waitDump(t, e, pid)
		if body := a.get(tab).Body.String(); !strings.Contains(body, "The dump of the prod database failed: "+want) || strings.Contains(body, "Download dump") {
			t.Errorf("%s: the tab lacks the failure %q", name, want)
		}
		if !strings.Contains(eventKinds(t, e, pid), "deploy.db_dump_failed: The dump of the prod database on node prod-1 failed: "+want) {
			t.Errorf("%s: no failure event", name)
		}
		if len(spools(e)) != 0 {
			t.Errorf("%s: a spool stayed: %v", name, spools(e))
		}
	}
	nodes.mu.Lock()
	nodes.block, nodes.exit, nodes.msg = nil, 1, "pg_dump: error: PGPASSWORD=abcdef123456 connection refused\npg_dump failed.\n"
	nodes.mu.Unlock()
	fail("pg_dump", "the dump on the node failed (exit 1): pg_dump: error: PGPASSWORD=[secret] connection refused")
	nodes.mu.Lock()
	nodes.exit = deploy.DBNoDatabase
	nodes.mu.Unlock()
	fail("no database", "no database runs on the node yet")
	nodes.mu.Lock()
	nodes.exit, nodes.header = 0, "DUMP 3000000000 "+strings.Repeat("0", 64)
	nodes.mu.Unlock()
	fail("too large", "the dump is 2.8 GiB, more than the 2.0 GiB Copperforge accepts")

	// A node that is not connected, and an environment without a node.
	nodes.mu.Lock()
	nodes.offline = map[int64]bool{prod: true}
	nodes.mu.Unlock()
	n := len(nodes.dbExecs())
	if f := flashOf(a.post(start, url.Values{"env": {"prod"}, "confirm": {"yes"}})); !strings.Contains(f, "agent is not connected") || len(nodes.dbExecs()) != n {
		t.Fatalf("offline: %q", f)
	}
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID = 0
	_ = e.store.SaveDeployConfig(ctx, cfg)
	if f := flashOf(a.post(start, url.Values{"env": {"dev"}, "confirm": {"yes"}})); !strings.Contains(f, "No dev node") {
		t.Fatalf("no dev node: %q", f)
	}
	// The database turned off.
	cfg.Database = false
	_ = e.store.SaveDeployConfig(ctx, cfg)
	if f := flashOf(a.post(start, url.Values{"env": {"prod"}, "confirm": {"yes"}})); !strings.Contains(f, "managed database is off") {
		t.Fatalf("off: %q", f)
	}
}

// TestNightlyDatabaseBackups covers the nightly backups: from 03:00 UTC,
// once a day per environment on its node, sequentially; skipped (and
// tried at a later tick) while the node is offline, a deployment runs or
// holds the project's lock; failures recorded and logged; a new node backs
// up again the same day; none when the database is off; and the tab
// showing the last one.
func TestNightlyDatabaseBackups(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, prod, dev, nodes := dbProject(t, e, a)
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if n := e.srv.runNightlyBackups(ctx, day.Add(2*time.Hour+59*time.Minute)); n != 0 {
		t.Fatalf("before 03:00: %d", n)
	}
	nodes.mu.Lock()
	nodes.offline = map[int64]bool{dev: true}
	nodes.mu.Unlock()
	if n := e.srv.runNightlyBackups(ctx, day.Add(3*time.Hour)); n != 1 {
		t.Fatalf("first tick: %d", n)
	}
	execs := nodes.dbExecs()
	if len(execs) != 1 || execs[0].Script != deploy.DBBackupScript || strings.Join(execs[0].Args, " ") != "shop nightly" || execs[0].Dir != "" || !execs[0].Capture {
		t.Fatalf("exec: %+v", execs)
	}
	b, err := e.store.GetDBBackup(ctx, pid, store.EnvProd)
	if err != nil || !b.OK() || b.NodeID != prod || !strings.HasPrefix(b.Detail, "Saved ~/postgres/shop/dumps/nightly-") {
		t.Fatalf("prod backup: %+v %v", b, err)
	}
	if _, err := e.store.GetDBBackup(ctx, pid, store.EnvDev); err == nil {
		t.Fatal("an offline node was backed up")
	}
	// The dev node is back: only it runs.
	nodes.mu.Lock()
	nodes.offline = nil
	nodes.mu.Unlock()
	if n := e.srv.runNightlyBackups(ctx, day.Add(3*time.Hour+10*time.Minute)); n != 1 {
		t.Fatalf("second tick: %d", n)
	}
	if n := e.srv.runNightlyBackups(ctx, day.Add(23*time.Hour)); n != 0 {
		t.Fatalf("same day again: %d", n)
	}
	if body := a.get("/projects/" + itoa(pid) + "/deploy").Body.String(); strings.Contains(body, "none yet") || !strings.Contains(body, "Saved ~/postgres/shop/dumps/nightly-") {
		t.Error("the tab does not show the last backup")
	}

	// The next day, a deployment holds the project: skipped.
	next := day.Add(27 * time.Hour)
	did, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "abc", Branch: "prod", Trigger: store.TriggerManual, Target: store.TargetNode})
	if err != nil {
		t.Fatal(err)
	}
	if n := e.srv.runNightlyBackups(ctx, next); n != 0 {
		t.Fatalf("during a deployment: %d", n)
	}
	_ = e.store.FinishDeployment(ctx, did, store.DeployCanceled, "", "")
	if !e.srv.dbLocks.tryLock(pid) {
		t.Fatal("lock")
	}
	if n := e.srv.runNightlyBackups(ctx, next); n != 0 {
		t.Fatalf("with the lock held: %d", n)
	}
	e.srv.dbLocks.unlock(pid)
	// The agent drops the connection, or the node is busy with the app:
	// postponed, not recorded, retried at the next tick.
	before, _ := e.store.ListDBBackups(ctx, pid)
	nodes.mu.Lock()
	nodes.execErr = fmt.Errorf("%w: connection lost", deploy.ErrNodeDisconnected)
	nodes.mu.Unlock()
	if n := e.srv.runNightlyBackups(ctx, next); n != 0 {
		t.Fatalf("disconnected: %d", n)
	}
	nodes.mu.Lock()
	nodes.execErr = nil
	nodes.mu.Unlock()
	e.srv.deployer.Nodes = &busyNodes{nodes}
	if n := e.srv.runNightlyBackups(ctx, next); n != 0 {
		t.Fatalf("busy: %d", n)
	}
	e.srv.deployer.Nodes = nodes
	if after, _ := e.store.ListDBBackups(ctx, pid); after[store.EnvProd] != before[store.EnvProd] || after[store.EnvDev] != before[store.EnvDev] {
		t.Fatalf("a postponed backup was recorded: %+v", after)
	}

	// Failures are recorded and logged; no running database is one.
	nodes.mu.Lock()
	nodes.exit, nodes.msg = 1, "pg_dump: error: connection to postgres://app:0123456789abcdef@db:5432/app failed\npg_dump failed: no backup was saved.\n" // pragma: allowlist secret
	nodes.mu.Unlock()
	if n := e.srv.runNightlyBackups(ctx, next); n != 2 {
		t.Fatalf("failing: %d", n)
	}
	b, _ = e.store.GetDBBackup(ctx, pid, store.EnvProd)
	if b.OK() || !strings.Contains(b.Error, "exit 1: pg_dump: error: connection to postgres://app:[secret]@db:5432/app failed / pg_dump failed") || strings.Contains(b.Error, "0123456789abcdef") {
		t.Fatalf("failure: %+v", b)
	}
	if evs := eventKinds(t, e, pid); !strings.Contains(evs, "deploy.db_backup_failed: The nightly backup of the prod database on node prod-1 failed") ||
		!strings.Contains(evs, "deploy.db_backup: Nightly backup of the dev database on node dev-1: Saved") {
		t.Errorf("events:\n%s", evs)
	}
	if body := a.get("/projects/" + itoa(pid) + "/deploy").Body.String(); !strings.Contains(body, `<span class="badge s-failed">failed</span>`) {
		t.Error("the tab does not show the failure")
	}
	nodes.mu.Lock()
	nodes.exit = deploy.DBNoDatabase
	nodes.mu.Unlock()
	// A new prod node backs up again the same day.
	prod2, _ := approvedNode(t, e, "prod-2", store.NodeProd)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.ProdNodeID = prod2
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if n := e.srv.runNightlyBackups(ctx, next.Add(time.Hour)); n != 1 {
		t.Fatalf("new node: %d", n)
	}
	// No database there yet: recorded as skipped, without a warning.
	if b, _ := e.store.GetDBBackup(ctx, pid, store.EnvProd); b.NodeID != prod2 || !b.OK() || !strings.Contains(b.Detail, "Skipped: no database runs on the node yet") {
		t.Fatalf("new node: %+v", b)
	}
	if evs := eventKinds(t, e, pid); strings.Contains(evs, "node prod-2") {
		t.Errorf("an event for a skipped backup:\n%s", evs)
	}
	// Off: nothing runs.
	cfg.Database = false
	_ = e.store.SaveDeployConfig(ctx, cfg)
	if n := e.srv.runNightlyBackups(ctx, next.Add(48*time.Hour)); n != 0 {
		t.Fatalf("off: %d", n)
	}
}

// TestDeploymentWaitsForBackup covers a deployment waiting, queued, for a
// running nightly backup of its project (the project lock), then running
// with the prod database dumped first.
func TestDeploymentWaitsForBackup(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _, _, nodes := dbProject(t, e, a)
	e.fake.Respond = reviewReply(`{"summary":"Sound.","findings":[]}`)
	tab := "/projects/" + itoa(pid) + "/deploy"
	// The backup holds the lock before the deployment starts.
	if !e.srv.dbLocks.tryLock(pid) {
		t.Fatal("lock")
	}
	locked := true
	defer func() {
		if locked {
			e.srv.dbLocks.unlock(pid)
		}
	}()
	if f := flashOf(a.post(tab+"/promote", url.Values{"confirm": {"yes"}})); !strings.HasPrefix(f, "ok|") {
		t.Fatalf("promote: %q", f)
	}
	list, _ := e.store.ListDeployments(context.Background(), pid, 5)
	var id int64
	if len(list) == 1 {
		id = list[0].ID // promote deployed
	} else {
		rec := a.post(tab+"/run", url.Values{"confirm": {"yes"}})
		id = deploymentIDFrom(rec.Header().Get("Location"))
	}
	time.Sleep(100 * time.Millisecond)
	if d, _ := e.store.GetDeployment(context.Background(), id); d.Status != store.DeployQueued || len(nodes.all()) != 0 || len(nodes.dbExecs()) != 0 {
		t.Fatalf("ran beside the backup: %s", d.Status)
	}
	e.srv.dbLocks.unlock(pid)
	locked = false
	d := e.waitDeployment(id)
	execs := nodes.dbExecs()
	if d.Status != store.DeploySucceeded || len(execs) != 1 || strings.Join(execs[0].Args, " ") != "shop predeploy" {
		t.Fatalf("deployment %s %q; db execs %+v", d.Status, d.Error, execs)
	}
	run := nodes.all()
	if len(run) == 0 || run[0].Script != deploy.NodeComposeCommand || !strings.Contains(strings.Join(run[0].Env, " "), "COPPERFORGE_DB_MAJOR=18") {
		t.Fatalf("deploy exec: %+v", run)
	}
	if !strings.Contains(d.Log, "Backing up the production database") {
		t.Fatalf("log:\n%s", d.Log)
	}
}
