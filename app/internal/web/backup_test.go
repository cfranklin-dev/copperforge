package web

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"copperforge/internal/backup"
	"copperforge/internal/db"
	"copperforge/internal/store"
)

const backupPass = "a long enough passphrase"

func (a *authed) importBackup(fields [][2]string, file []byte) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range fields {
		_ = mw.WriteField(f[0], f[1])
	}
	if file != nil {
		fw, _ := mw.CreateFormFile("file", "copperforge.tar.gz.enc")
		_, _ = fw.Write(file)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/settings/backup/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

// TestBackupExportImport covers issue #124 end to end: export one instance,
// import the file into another, apply it as the next start would, and find
// the first instance's data (settings, projects, repositories) there.
func TestBackupExportImport(t *testing.T) {
	ctx := context.Background()
	src := newTestEnv(t, withPassword)
	a := src.authed()
	if err := src.store.SetSetting(ctx, "backup_probe", "from source"); err != nil {
		t.Fatal(err)
	}
	pid, err := src.store.CreateProject(ctx, store.Project{Name: "Exported project", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	// Bigger than the 2 MiB default body cap, so the import's own cap is used.
	big := bytes.Repeat([]byte("0123456789abcdef"), 3<<16)
	repo := src.srv.repos.Manager().Path(pid)
	if err := os.MkdirAll(filepath.Join(repo, "objects", "pack"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "objects", "pack", "p.pack"), big, 0o600); err != nil {
		t.Fatal(err)
	}

	if rec := a.post("/settings/backup/export", url.Values{"passphrase": {backupPass}, "passphrase2": {"something else entirely"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "do not match") {
		t.Fatalf("mismatch: %d", rec.Code)
	}
	if rec := a.post("/settings/backup/export", url.Values{"passphrase": {"short"}, "passphrase2": {"short"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("short passphrase: %d", rec.Code)
	}
	rec := a.post("/settings/backup/export", url.Values{"passphrase": {backupPass}, "passphrase2": {backupPass}})
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/octet-stream" ||
		!strings.Contains(rec.Header().Get("Content-Disposition"), ".tar.gz.enc") {
		t.Fatalf("export: %d %v", rec.Code, rec.Header())
	}
	file := rec.Body.Bytes()
	if bytes.Contains(file, []byte("from source")) {
		t.Fatal("export is not encrypted")
	}
	if left, _ := filepath.Glob(filepath.Join(src.srv.cfg.DataDir, backup.TempPrefix+"*")); len(left) != 0 {
		t.Fatalf("export left %v", left)
	}

	dst := newTestEnv(t, withPassword)
	restarted := make(chan struct{}, 1)
	dst.srv.SetRestart(func() { restarted <- struct{}{} })
	b := dst.authed()
	for name, fields := range map[string][][2]string{
		"wrong passphrase": {{"passphrase", "not the passphrase"}, {"confirm", "yes"}},
		"no confirm":       {{"passphrase", backupPass}},
	} {
		rec := b.importBackup(fields, file)
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "alert error") {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
		if backup.Pending(dst.srv.cfg.DataDir) {
			t.Fatalf("%s: left a pending restore", name)
		}
	}
	if rec := b.importBackup([][2]string{{"passphrase", backupPass}, {"confirm", "yes"}}, file[:len(file)-100]); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("truncated: %d %s", rec.Code, rec.Body)
	}
	rec = b.importBackup([][2]string{{"passphrase", backupPass}, {"confirm", "yes"}}, file)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "alert ok") {
		t.Fatalf("import: %d %s", rec.Code, rec.Body)
	}
	select {
	case <-restarted:
	case <-time.After(30 * time.Second):
		t.Fatal("import did not restart the server")
	}
	if !strings.Contains(b.get("/settings").Body.String(), "import waiting for restart") {
		t.Fatal("settings page does not show the pending import")
	}

	// What main does at the next start.
	dir := dst.srv.cfg.DataDir
	if ok, err := backup.ApplyPending(dir); err != nil || !ok {
		t.Fatalf("apply: %v %v", ok, err)
	}
	d, err := db.Open(ctx, filepath.Join(dir, "agentflow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st := store.New(d)
	if v, _, _ := st.GetSetting(ctx, "backup_probe"); v != "from source" {
		t.Fatalf("setting %q", v)
	}
	if p, err := st.GetProject(ctx, pid); err != nil || p.Name != "Exported project" {
		t.Fatalf("project: %v %v", p, err)
	}
	var sessions int
	if err := d.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("sessions came back with the restore: %d %v", sessions, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "repos", filepath.Base(repo), "objects", "pack", "p.pack"))
	if err != nil || !bytes.Equal(got, big) {
		t.Fatalf("repository not restored: %v", err)
	}
}

func TestBackupCancelAndCSRF(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	dir := e.srv.cfg.DataDir
	if err := os.MkdirAll(filepath.Join(dir, backup.PendingDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if rec := a.post("/settings/backup/cancel", nil); rec.Code != http.StatusSeeOther || backup.Pending(dir) {
		t.Fatalf("cancel: %d pending %v", rec.Code, backup.Pending(dir))
	}
	// The import needs the CSRF header like every other unsafe request.
	req := httptest.NewRequest(http.MethodPost, "/settings/backup/import", strings.NewReader("x"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
	req.AddCookie(a.cookie)
	if rec := e.do(req); rec.Code != http.StatusForbidden {
		t.Fatalf("no CSRF token: %d", rec.Code)
	}
}

// TestBackupImportOutlivesReadTimeout checks that an import upload is not
// cut off by the server's ReadTimeout (30s in production) on a real
// connection through the middleware's response writer wrappers.
func TestBackupImportOutlivesReadTimeout(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ts := httptest.NewUnstartedServer(e.srv.Handler())
	ts.Config.ReadTimeout = 300 * time.Millisecond
	ts.Start()
	defer ts.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		_ = mw.WriteField("passphrase", backupPass)
		_ = mw.WriteField("confirm", "yes")
		fw, _ := mw.CreateFormFile("file", "x.tar.gz.enc")
		_, _ = fw.Write([]byte("CFBACKUP"))
		time.Sleep(900 * time.Millisecond) // past the ReadTimeout
		_, _ = fw.Write(bytes.Repeat([]byte{1}, 200))
		_ = mw.Close()
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/settings/backup/import", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("HX-Request", "true")
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	// The header that arrived after the pause was read and judged (its key
	// parameters are invalid); a cut-off read would report a wrong
	// passphrase instead.
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(body), "unsupported key parameters") {
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
}
