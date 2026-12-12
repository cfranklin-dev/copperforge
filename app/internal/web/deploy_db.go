package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"copperforge/internal/backup"
	"copperforge/internal/deploy"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Managed PostgreSQL (issue #127, package deploy for the node scripts).
// Copperforge's side of it: the nightly backups (a ticker that sends each
// environment's node the fixed backup script, as coppersmith, once a day),
// and dumps an administrator downloads. A download is made in the
// background, because a large dump takes longer than a proxy waits for a
// response: the node streams it through the app exec's output (base64,
// decoded by deploy.DumpReceiver into a spool file in the data directory,
// never /tmp or memory), the Deploy tab polls until it is ready, and a
// plain form downloads it once.

// projectLocks serialises a project's deployments with its nightly
// database backups: a deployment waits for a running backup, and a
// backup is skipped while a deployment runs (it tries again later).
type projectLocks struct {
	mu   sync.Mutex
	held map[int64]chan struct{}
}

// tryLock takes a project's lock if it is free.
func (l *projectLocks) tryLock(id int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, busy := l.held[id]; busy {
		return false
	}
	if l.held == nil {
		l.held = map[int64]chan struct{}{}
	}
	l.held[id] = make(chan struct{})
	return true
}

// lock waits for a project's lock; false when ctx ended first.
func (l *projectLocks) lock(ctx context.Context, id int64) bool {
	for {
		if l.tryLock(id) {
			return true
		}
		l.mu.Lock()
		ch := l.held[id]
		l.mu.Unlock()
		if ch == nil {
			continue
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// unlock releases a project's lock.
func (l *projectLocks) unlock(id int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ch, ok := l.held[id]; ok {
		close(ch)
		delete(l.held, id)
	}
}

// dbDumpTTL is how long a finished dump waits to be downloaded.
const dbDumpTTL = 30 * time.Minute

// dbDumpJob is a dump being made for download, or one waiting for it.
type dbDumpJob struct {
	Env     string
	Node    string
	Running bool
	Error   string // why it failed ("" = ready, when not running)
	Size    int64
	Done    time.Time
	dir     string // its spool directory in the data directory
	path    string
	name    string // the download's file name
}

// SizeText is the dump's size for people.
func (j dbDumpJob) SizeText() string { return deploy.SizeText(j.Size) }

// dbDumpJobs are the dumps by project and environment, one each.
type dbDumpJobs struct {
	mu   sync.Mutex
	jobs map[string]*dbDumpJob
}

func dumpKey(projectID int64, env string) string { return strconv.FormatInt(projectID, 10) + ":" + env }

// start registers a new dump; false when one is still being made. A
// finished one is replaced (its file removed).
func (j *dbDumpJobs) start(projectID int64, env, node string) (*dbDumpJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.jobs == nil {
		j.jobs = map[string]*dbDumpJob{}
	}
	k := dumpKey(projectID, env)
	if old := j.jobs[k]; old != nil {
		if old.Running {
			return nil, false
		}
		removeSpool(old.dir)
	}
	job := &dbDumpJob{Env: env, Node: node, Running: true}
	j.jobs[k] = job
	return job, true
}

// finish records a dump's end: ready (path set) or failed.
func (j *dbDumpJobs) finish(job *dbDumpJob, dir, path, name string, size int64, failure string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	job.Running, job.Done, job.Error = false, time.Now(), failure
	if failure == "" {
		job.dir, job.path, job.name, job.Size = dir, path, name, size
	}
}

// get returns a copy of a project's dump in an environment.
func (j *dbDumpJobs) get(projectID int64, env string) (dbDumpJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if job := j.jobs[dumpKey(projectID, env)]; job != nil {
		return *job, true
	}
	return dbDumpJob{}, false
}

// running reports whether a dump of the project is being made.
func (j *dbDumpJobs) running(projectID int64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	prefix := strconv.FormatInt(projectID, 10) + ":"
	for k, job := range j.jobs {
		if strings.HasPrefix(k, prefix) && job.Running {
			return true
		}
	}
	return false
}

// take removes and returns a ready dump (downloads are single use).
func (j *dbDumpJobs) take(projectID int64, env string) (dbDumpJob, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	k := dumpKey(projectID, env)
	job := j.jobs[k]
	if job == nil || job.Running || job.Error != "" || job.path == "" {
		return dbDumpJob{}, false
	}
	delete(j.jobs, k)
	return *job, true
}

// expire forgets dumps finished longer than dbDumpTTL ago, removing their
// files.
func (j *dbDumpJobs) expire(now time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for k, job := range j.jobs {
		if !job.Running && now.Sub(job.Done) > dbDumpTTL {
			removeSpool(job.dir)
			delete(j.jobs, k)
		}
	}
}

// removeSpool removes a dump's spool directory (only one Copperforge
// made: a backup.TempPrefix directory).
func removeSpool(dir string) {
	if dir != "" && strings.HasPrefix(filepath.Base(dir), backup.TempPrefix) {
		_ = os.RemoveAll(dir)
	}
}

// dbEnvView is one environment's database on the Deploy tab.
type dbEnvView struct {
	Env    string
	Node   string
	Backup *store.DBBackup // the last nightly backup
	Job    *dbDumpJob      // a dump for download
}

// dbViews lists the database of each environment with a node.
func (s *Server) dbViews(ctx context.Context, p store.Project, t deployTab) ([]dbEnvView, error) {
	if !t.Config.DatabaseOn() || t.Config.Target != store.TargetNode {
		return nil, nil
	}
	backups, err := s.store.ListDBBackups(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	var out []dbEnvView
	for _, env := range []string{store.EnvProd, store.EnvDev} {
		if t.Config.NodeFor(env) == 0 {
			continue
		}
		v := dbEnvView{Env: env, Node: t.ProdNode}
		if env == store.EnvDev {
			v.Node = t.DevNode
		}
		if b, ok := backups[env]; ok {
			v.Backup = &b
		}
		if job, ok := s.dbDumps.get(p.ID, env); ok {
			v.Job = &job
		}
		out = append(out, v)
	}
	return out, nil
}

// handleDBDumpStart makes a fresh dump of an environment's database for
// download (confirmed): the node runs the fixed dump script as coppersmith
// in the background; the Deploy tab shows it when it is ready.
func (s *Server) handleDBDumpStart(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok || !s.confirmed(w, r, "Making a database dump") {
		return
	}
	ctx := r.Context()
	p := d.Project
	back := deployURL(p.ID) + "#deploy-database"
	env := r.PostFormValue("env")
	if env != store.EnvProd && env != store.EnvDev {
		s.errorPage(w, r, http.StatusBadRequest, "Choose the prod or dev database.")
		return
	}
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	nodeID := cfg.NodeFor(env)
	refuse := func(msg string) {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, back)
	}
	switch {
	case !cfg.DatabaseOn() || cfg.Target != store.TargetNode:
		refuse("The managed database is off for this project.")
		return
	case nodeID == 0:
		refuse("No " + env + " node is set for this project.")
		return
	}
	node, connected, err := s.deployer.Nodes.Node(ctx, nodeID)
	switch {
	case err != nil:
		refuse("Could not load the " + env + " node: " + err.Error())
		return
	case node.Status != store.NodeActive || !connected:
		refuse("Node " + node.Name + "'s agent is not connected, so its database cannot be dumped now.")
		return
	}
	s.dbDumps.expire(time.Now())
	job, started := s.dbDumps.start(p.ID, env, node.Name)
	if !started {
		s.setFlash(w, r, "warn", "A dump of the "+env+" database is already being made.")
		s.redirect(w, r, back)
		return
	}
	dir := store.AppDirName(cfg.DeployDir, p.Name)
	ectx := context.WithoutCancel(ctx) // events keep the actor (issue #96)
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "deploy.db_dump",
		fmt.Sprintf("A dump of the %s database on node %s was requested for download", env, node.Name))
	s.chatWG.Add(1)
	go func() {
		defer s.chatWG.Done()
		s.runDBDump(s.chatCtx, ectx, job, p.ID, nodeID, dir)
	}()
	s.setFlash(w, r, "ok", "Making a dump of the "+env+" database on "+node.Name+"; it can be downloaded here when it is ready.")
	s.redirect(w, r, back)
}

// runDBDump runs the dump script on the node and spools the dump.
func (s *Server) runDBDump(ctx, ectx context.Context, job *dbDumpJob, projectID, nodeID int64, dir string) {
	failed := func(msg string) {
		msg = clipText(deploy.Scrub(msg), 600)
		s.dbDumps.finish(job, "", "", "", 0, msg)
		_ = s.store.AddProjectEvent(ectx, projectID, "warn", "deploy.db_dump_failed",
			fmt.Sprintf("The dump of the %s database on node %s failed: %s", job.Env, job.Node, msg))
	}
	tmp, err := os.MkdirTemp(s.cfg.DataDir, backup.TempPrefix) // the data volume, not /tmp (a tmpfs)
	if err != nil {
		failed("could not make room for it: " + err.Error())
		return
	}
	path := filepath.Join(tmp, "dump")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		removeSpool(tmp)
		failed("could not make room for it: " + err.Error())
		return
	}
	dctx, cancel := context.WithTimeout(ctx, time.Duration(deploy.DBDumpTimeout+60)*time.Second)
	rcv := &deploy.DumpReceiver{W: f, Max: deploy.MaxDumpBytes, Stop: cancel}
	done, err := s.deployer.Nodes.Exec(dctx, nodeID, nodeproto.AppExec{ID: dbExecID("dbdl", projectID, job.Env), Script: deploy.DBDumpScript,
		Args: []string{dir}, Timeout: deploy.DBDumpTimeout}, rcv)
	cancel()
	rerr := rcv.Err() // the receiver stopped the transfer (too large, malformed)
	size, ferr := rcv.Finish()
	cerr := f.Close()
	var msg string
	switch {
	case rerr != nil:
		msg = rerr.Error()
	case errors.Is(err, deploy.ErrNodeDisconnected):
		msg = "the node's agent disconnected during the dump"
	case err != nil:
		msg = "the node: " + err.Error()
	case done.Exit == deploy.DBNoDatabase && done.Error == "":
		msg = "no database runs on the node yet: deploy with the managed database on first"
	case done.Exit != 0 || done.Error != "":
		msg = fmt.Sprintf("the dump on the node failed (exit %d)%s", done.Exit, errText(done.Error))
		if m := rcv.Messages(); m != "" {
			msg += ": " + m
		}
	case ferr != nil:
		msg = ferr.Error()
	case cerr != nil:
		msg = "save the dump: " + cerr.Error()
	}
	if msg != "" {
		removeSpool(tmp)
		failed(msg)
		return
	}
	name := fmt.Sprintf("%s-%s-%s.dump", dir, job.Env, time.Now().UTC().Format("20060102-150405"))
	s.dbDumps.finish(job, tmp, path, name, size, "")
}

func errText(e string) string {
	if e == "" {
		return ""
	}
	return ", " + e
}

// clipText cuts s to n bytes (at a rune boundary).
func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// handleDBDumpPoll answers 204 while a dump of the project is being made,
// then the Deploy tab.
func (s *Server) handleDBDumpPoll(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	if s.dbDumps.running(id) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.handleProjectDeploy(w, r)
}

// handleDBDumpDownload sends a ready dump once (a plain form post, so the
// browser saves the file) and removes it. The file holds the app's data,
// so the download is logged.
func (s *Server) handleDBDumpDownload(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "deploy")
	if !ok {
		return
	}
	p := d.Project
	env := r.PostFormValue("env")
	job, ok := s.dbDumps.take(p.ID, env)
	if !ok {
		s.setFlash(w, r, "error", "No dump of that database is waiting to be downloaded: make a new one (a dump waits "+dbDumpTTL.String()+" and can be downloaded once).")
		s.redirect(w, r, deployURL(p.ID)+"#deploy-database")
		return
	}
	defer removeSpool(job.dir)
	f, err := os.Open(job.path)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+job.name+`"`)
	w.Header().Set("Content-Length", strconv.FormatInt(job.Size, 10))
	w.Header().Set("Cache-Control", "no-store")
	_, err = io.Copy(w, f)
	// The download may have been cut off; it is logged either way.
	state := ""
	if err != nil {
		state = " (the download was interrupted)"
	}
	_ = s.store.AddProjectEvent(context.WithoutCancel(r.Context()), p.ID, "info", "deploy.db_dump_downloaded",
		fmt.Sprintf("Downloaded a dump of the %s database made on node %s (%s)%s", job.Env, job.Node, job.SizeText(), state))
}

// dbBackupTick is how often the nightly backups are checked.
var dbBackupTick = 10 * time.Minute

// dbBackupLoop runs the nightly backups (and forgets unclaimed dumps)
// until ctx ends.
func (s *Server) dbBackupLoop(ctx context.Context) {
	t := time.NewTicker(dbBackupTick)
	defer t.Stop()
	for {
		s.runNightlyBackups(ctx, time.Now())
		s.dbDumps.expire(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runNightlyBackups backs up, one at a time, every environment database
// that has not had its nightly backup on its current node today (UTC),
// from deploy.NightlyBackupHour on. Nodes that are not connected, run a
// setup, install an update, lose the connection or are busy with the app,
// and projects with a deployment running, are skipped and tried at a later
// tick; a failure of the script itself is recorded (tried the next day).
// It returns how many backups ran (recorded).
func (s *Server) runNightlyBackups(ctx context.Context, now time.Time) int {
	now = now.UTC()
	if now.Hour() < deploy.NightlyBackupHour {
		return 0
	}
	list, err := s.store.DatabaseProjects(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("nightly database backups", "err", err)
		}
		return 0
	}
	ran := 0
	for _, dp := range list {
		for _, env := range []string{store.EnvProd, store.EnvDev} {
			if ctx.Err() != nil {
				return ran
			}
			nodeID := dp.NodeFor(env)
			if nodeID == 0 {
				continue
			}
			if b, err := s.store.GetDBBackup(ctx, dp.ProjectID, env); err == nil && b.NodeID == nodeID && sameUTCDay(b.At, now) {
				continue
			}
			if s.nightlyBackup(ctx, dp, env, nodeID, now) {
				ran++
			}
		}
	}
	return ran
}

func sameUTCDay(a, b time.Time) bool {
	ay, am, ad := a.UTC().Date()
	by, bm, bd := b.UTC().Date()
	return ay == by && am == bm && ad == bd
}

// nightlyBackup backs up one environment's database; false when it was
// skipped (tried again later).
func (s *Server) nightlyBackup(ctx context.Context, dp store.DatabaseProject, env string, nodeID int64, now time.Time) bool {
	node, connected, err := s.deployer.Nodes.Node(ctx, nodeID)
	if err != nil || !connected || node.Status != store.NodeActive || node.Role != env || s.nodeHub.Updating(nodeID) || s.nodeSetupRunning(nodeID) {
		return false
	}
	if !s.dbLocks.tryLock(dp.ProjectID) {
		return false
	}
	defer s.dbLocks.unlock(dp.ProjectID)
	if active, err := s.store.DeploymentActive(ctx, dp.ProjectID); err != nil || active {
		return false
	}
	dir := store.AppDirName(dp.DeployDir, dp.ProjectName)
	bctx, cancel := context.WithTimeout(ctx, time.Duration(deploy.DBBackupTimeout+60)*time.Second)
	done, err := s.deployer.Nodes.Exec(bctx, nodeID, nodeproto.AppExec{ID: dbExecID("dbn", dp.ProjectID, env), Script: deploy.DBBackupScript,
		Args: []string{dir, "nightly"}, Timeout: deploy.DBBackupTimeout, Capture: true}, io.Discard)
	cancel()
	switch {
	case ctx.Err() != nil:
		return false // shutting down: not an attempt
	case err != nil && !errors.Is(err, context.DeadlineExceeded),
		done.Exit == -1 && strings.Contains(done.Error, "busy"):
		// The node could not be reached, dropped the connection, or was busy
		// with other runs of the app: not an attempt, the next tick retries.
		// (A dump the node keeps running after a disconnect is still saved;
		// the retry makes one more, and pruning keeps the newest.)
		s.log.Info("nightly database backup postponed", "project", dp.ProjectID, "env", env, "node", nodeID, "err", err, "reply", done.Error)
		return false
	}
	out := deploy.Scrub(strings.TrimSpace(done.Output))
	b := store.DBBackup{ProjectID: dp.ProjectID, Env: env, NodeID: nodeID, At: now}
	skipped := false
	switch {
	case err != nil: // it ran past its deadline
		b.Error = "the backup did not finish within " + (time.Duration(deploy.DBBackupTimeout) * time.Second).String()
	case done.Exit == deploy.DBNoDatabase && done.Error == "":
		// Nothing to back up yet (never deployed with the database on):
		// recorded on the Deploy tab, but no warning every night.
		skipped = true
		b.Detail = "Skipped: no database runs on the node yet (the next deployment with the managed database on starts it)"
	case done.Exit != 0 || done.Error != "":
		b.Error = fmt.Sprintf("exit %d%s: %s", done.Exit, errText(done.Error), lastLines(out, 3))
	default:
		b.Detail = lastLines(firstLines(out, "Saved "), 1)
	}
	b.Error = clipText(deploy.Scrub(b.Error), 600)
	b.Detail = clipText(b.Detail, 300)
	wctx := context.WithoutCancel(ctx)
	if err := s.store.RecordDBBackup(wctx, b); err != nil {
		s.log.Warn("record a nightly database backup", "project", dp.ProjectID, "env", env, "err", err)
	}
	switch {
	case b.Error != "":
		_ = s.store.AddProjectEvent(wctx, dp.ProjectID, "warn", "deploy.db_backup_failed",
			fmt.Sprintf("The nightly backup of the %s database on node %s failed: %s", env, node.Name, b.Error))
	case skipped:
	default:
		_ = s.store.AddProjectEvent(wctx, dp.ProjectID, "info", "deploy.db_backup",
			fmt.Sprintf("Nightly backup of the %s database on node %s: %s", env, node.Name, b.Detail))
	}
	return true
}

// lastLines is the last n non-empty lines of s, joined by " / ".
func lastLines(s string, n int) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keep = append(keep, l)
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	return strings.Join(keep, " / ")
}

// firstLines keeps the lines of s that start with prefix (s itself when
// none does).
func firstLines(s, prefix string) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), prefix) {
			keep = append(keep, strings.TrimSpace(l))
		}
	}
	if len(keep) == 0 {
		return s
	}
	return strings.Join(keep, "\n")
}

// dbExecID names an app exec of a database job.
func dbExecID(what string, projectID int64, env string) string {
	return what + "-" + strconv.FormatInt(projectID, 10) + "-" + env + "-" + strconv.FormatInt(time.Now().UnixNano()%1e12, 36)
}
