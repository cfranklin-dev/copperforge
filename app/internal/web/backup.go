package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"copperforge/internal/backup"
	"copperforge/internal/db"
)

// Instance export and import (issue #124): the database and every project
// repository as one passphrase-encrypted .tar.gz. An import is extracted
// and checked beside the live data, then put in place by the next start
// (backup.ApplyPending in main), so nothing in use is replaced underneath
// the running server.

const (
	backupImportPath = "/settings/backup/import"
	// maxBackupUpload caps an import upload; limitBody applies it to
	// backupImportPath only. Reverse proxies have their own limit.
	maxBackupUpload = int64(64) << 30
	// backupUploadTime bounds reading an upload, past the server's
	// ReadTimeout, which would cut off any large file.
	backupUploadTime = 6 * time.Hour
	maxBackupField   = 4 << 10
)

// SetRestart sets the function that stops the server so it can start again
// (main passes its signal context's stop). Under Docker Compose the restart
// policy brings Copperforge back, which applies a pending restore.
func (s *Server) SetRestart(f func()) { s.restart = f }

type backupView struct {
	Pending bool   // a checked restore waits for the next start
	Error   string // export form error
}

type backupResult struct {
	OK      bool
	Message string
}

func checkPassphrase(p, again string) string {
	switch {
	case len(p) < backup.MinPassphrase:
		return fmt.Sprintf("Choose a passphrase of at least %d characters.", backup.MinPassphrase)
	case p != again:
		return "The passphrases do not match."
	}
	return ""
}

// handleBackupExport streams the encrypted export as a download.
func (s *Server) handleBackupExport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pass := r.PostFormValue("passphrase")
	if msg := checkPassphrase(pass, r.PostFormValue("passphrase2")); msg != "" {
		d, err := s.settingsData(ctx)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Backup.Error = msg
		d.NodeDerived = strings.TrimRight(s.baseURL(r), "/")
		s.page(w, r, http.StatusUnprocessableEntity, "settings", "settings", "Settings", d)
		return
	}
	// The snapshot goes in the data directory, not /tmp (a tmpfs in the
	// container), and is taken before any header is written so a failure
	// is still a proper error page.
	tmp, err := os.MkdirTemp(s.cfg.DataDir, backup.TempPrefix)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, backup.DBName)
	if err := s.store.Snapshot(ctx, snap); err != nil {
		s.serverError(w, r, err)
		return
	}
	version, err := db.LatestVersion()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	repos := s.repos.Manager()
	name := "copperforge-" + time.Now().UTC().Format("20060102-150405") + ".tar.gz.enc"
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	err = backup.Export(ctx, w, pass, backup.Source{DB: snap, SchemaVersion: version, ReposDir: repos.Root(), LockRepo: repos.Hold, TempDir: tmp})
	// The download may have been aborted; the event is still recorded.
	ectx := context.WithoutCancel(ctx)
	if err != nil {
		// Headers are gone; the cut-off file fails to decrypt on import.
		s.log.Error("backup export failed", "err", err)
		_ = s.store.AddEvent(ectx, 0, "error", "settings.backup_export", "Instance export failed: "+err.Error())
		return
	}
	_ = s.store.AddEvent(ectx, 0, "info", "settings.backup_export", "Exported the instance ("+name+")")
}

// handleBackupImport receives an export file and stages it for the next
// start. The form is posted by htmx (CSRF token in the header), so the
// body is read here as a stream and never parsed into memory or /tmp; the
// passphrase and confirm fields must come before the file.
func (s *Server) handleBackupImport(w http.ResponseWriter, r *http.Request) {
	fail := func(status int, msg string) {
		s.fragment(w, r, status, "settings", "backup-result", backupResult{Message: msg})
	}
	if !s.restoreMu.TryLock() {
		fail(http.StatusConflict, "Another import is in progress.")
		return
	}
	defer s.restoreMu.Unlock()
	if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(backupUploadTime)); err != nil {
		s.log.Warn("backup import: cannot extend the read deadline; large uploads may be cut off", "err", err)
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(http.StatusBadRequest, "Choose an export file.")
		return
	}
	fields := map[string]string{}
	var file *multipart.Part
	for file == nil {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(http.StatusBadRequest, "The upload was cut off.")
			return
		}
		switch name := part.FormName(); name {
		case "passphrase", "confirm":
			b, err := io.ReadAll(io.LimitReader(part, maxBackupField+1))
			if err != nil || len(b) > maxBackupField {
				fail(http.StatusBadRequest, "The form is malformed.")
				return
			}
			fields[name] = string(b)
		case "file":
			file = part
		}
	}
	switch {
	case fields["confirm"] != "yes":
		fail(http.StatusUnprocessableEntity, "Tick the box to confirm that the import replaces all data on this instance.")
		return
	case fields["passphrase"] == "":
		fail(http.StatusUnprocessableEntity, "Enter the passphrase the export was made with.")
		return
	case file == nil:
		fail(http.StatusUnprocessableEntity, "Choose an export file.")
		return
	}
	defer file.Close()

	ctx := r.Context()
	m, err := backup.Import(ctx, file, fields["passphrase"], s.cfg.DataDir, backup.DefaultLimits, db.PrepareRestore)
	if err != nil {
		s.log.Warn("backup import refused", "err", err)
		msg := err.Error()
		if errors.Is(err, backup.ErrDecrypt) {
			msg = "Wrong passphrase, or the file is not a complete Copperforge export."
		}
		fail(http.StatusUnprocessableEntity, "Nothing was changed. "+upperFirst(msg))
		return
	}
	s.log.Info("backup import staged; restarting to apply it", "created", m.Created, "repositories", m.Projects)
	_ = s.store.AddEvent(ctx, 0, "warn", "settings.backup_import",
		fmt.Sprintf("Imported an instance export from %s (%d repositories); it replaces all data at the next start", m.Created.Format(time.RFC3339), m.Projects))
	msg := "The export from " + m.Created.Format("2 Jan 2006 15:04 MST") + " is checked and replaces all data when Copperforge starts again. "
	if s.restart != nil {
		msg += "Copperforge is restarting now; under Docker Compose it comes back by itself (a native install must be started again). Then sign in again."
		go func() {
			time.Sleep(time.Second) // let this reply reach the browser
			s.restart()
		}()
	} else {
		msg += "Restart Copperforge to finish."
	}
	s.fragment(w, r, http.StatusOK, "settings", "backup-result", backupResult{OK: true, Message: msg})
}

// handleBackupCancel drops a restore that waits for the next start.
func (s *Server) handleBackupCancel(w http.ResponseWriter, r *http.Request) {
	if !s.restoreMu.TryLock() {
		s.errorPage(w, r, http.StatusConflict, "An import is in progress.")
		return
	}
	defer s.restoreMu.Unlock()
	if err := backup.CancelPending(s.cfg.DataDir); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "settings.backup_import", "Canceled the pending instance import")
	s.setFlash(w, r, "ok", "The pending import was canceled; the current data stays.")
	s.redirect(w, r, "/settings#backup")
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
