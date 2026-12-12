package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"copperforge/internal/store"
)

// Update Copperforge (issue #129). The image has no source, git or Docker
// access, so the work is done on the host by docker/updater.py, which polls
// /updater/poll over loopback with AGENTFLOW_UPDATER_TOKEN: on a check it
// fetches the checkout's upstream and reports the new commits; on an
// update the administrator confirmed it fast-forwards to exactly the
// commit they saw and runs docker compose up -d --build, reporting progress
// through the restart. The state lives in the settings table so it
// survives that restart. The updater's reports are untrusted text: they
// are validated, capped and only ever shown escaped.

const (
	settingUpdateState = "update_state"
	updaterHeader      = "X-Updater-Token"
	// updaterSeen is how recently the updater must have polled to count as
	// running.
	updaterSeen     = 30 * time.Second
	maxUpdateLog    = 20000
	maxUpdateCommit = 100
	maxUpdateDirty  = 50
)

// Update states.
const (
	updIdle      = ""
	updCheck     = "check"    // requested, not picked up yet
	updChecking  = "checking" // the updater is fetching
	updChecked   = "checked"
	updApply     = "update" // confirmed, not picked up yet
	updUpdating  = "updating"
	updDone      = "done"
	updFailed    = "failed"
	updateMaxAge = 30 * time.Minute // an update that never reported back is stale
	// requestMaxAge expires a check or update nobody picked up.
	requestMaxAge = 2 * time.Minute
)

var (
	shaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	refRe = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,100}$`)
)

type updateCommit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
}

// updateState is the persisted state of the update flow.
type updateState struct {
	Status    string         `json:"status"`
	Branch    string         `json:"branch,omitempty"`
	Head      string         `json:"head,omitempty"`   // the checkout's commit
	Built     string         `json:"built,omitempty"`  // the last commit an update built and started
	Remote    string         `json:"remote,omitempty"` // the upstream's commit
	Commits   []updateCommit `json:"commits,omitempty"`
	Dirty     []string       `json:"dirty,omitempty"`  // locally modified tracked files
	Target    string         `json:"target,omitempty"` // the commit an update goes to
	Log       string         `json:"log,omitempty"`
	Error     string         `json:"error,omitempty"`
	By        string         `json:"by,omitempty"`
	UpdatedAt time.Time      `json:"updated_at"`
}

// Pending reports whether the updater is (or should be) working, so the
// card keeps polling.
func (u updateState) Pending() bool {
	switch u.Status {
	case updCheck, updChecking, updApply, updUpdating:
		return true
	}
	return false
}

// Rebuild reports whether a check found no new commits but the checkout
// is not what the last update built: a build failed after the checkout
// moved, or someone pulled on the host. Update then rebuilds the checkout.
func (u updateState) Rebuild() bool {
	return u.Status == updChecked && len(u.Commits) == 0 && u.Head != "" && u.Built != "" && u.Head != u.Built
}

// Short is a commit's short form.
func (updateState) Short(h string) string { return shortSHA(h) }

func (s *Server) loadUpdate(ctx context.Context) updateState {
	var u updateState
	if v, ok, err := s.store.GetSetting(ctx, settingUpdateState); err == nil && ok {
		_ = json.Unmarshal([]byte(v), &u)
	}
	// A request nobody picked up, or an update that never reported back,
	// does not block the button forever.
	age := time.Since(u.UpdatedAt)
	switch {
	case (u.Status == updCheck || u.Status == updApply) && age > requestMaxAge:
		u.Status, u.Error = updFailed, "the updater on the host did not pick up the request; is it running?"
	case u.Pending() && age > updateMaxAge:
		u.Status, u.Error = updFailed, "the updater did not finish in time; check docker/updater.py on the host"
	}
	return u
}

func (s *Server) saveUpdate(ctx context.Context, u updateState) error {
	u.UpdatedAt = time.Now().UTC()
	if len(u.Log) > maxUpdateLog {
		u.Log = "…" + u.Log[len(u.Log)-maxUpdateLog:]
	}
	b, err := json.Marshal(u)
	if err != nil {
		return err
	}
	return s.store.SetSetting(ctx, settingUpdateState, string(b))
}

// updateView is the Settings page's Updates card.
type updateView struct {
	Configured bool // AGENTFLOW_UPDATER_TOKEN is set
	Running    bool // the updater polled recently
	State      updateState
	Message    string
}

func (s *Server) updateView(ctx context.Context) updateView {
	seen := s.updaterSeen.Load()
	return updateView{Configured: s.cfg.UpdaterToken != "", State: s.loadUpdate(ctx),
		Running: seen > 0 && time.Since(time.Unix(seen, 0)) < updaterSeen}
}

func (s *Server) renderUpdate(w http.ResponseWriter, r *http.Request, status int, v updateView) {
	s.fragment(w, r, status, "settings", "update-card", v)
}

// handleUpdateStatus is the polled Updates card.
func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	s.renderUpdate(w, r, http.StatusOK, s.updateView(r.Context()))
}

// handleUpdateCheck asks the updater to look for new commits.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := s.updateView(ctx)
	switch {
	case !v.Configured:
		v.Message = "Updates are not set up: see below."
	case v.State.Pending():
		v.Message = "The updater is already working."
	case !v.Running:
		v.Message = "The updater on the host is not running: start it first (see the deployment docs, Updating Copperforge)."
	default:
		u := updateState{Status: updCheck, By: updateActor(ctx), Built: v.State.Built}
		if err := s.saveUpdate(ctx, u); err != nil {
			s.serverError(w, r, err)
			return
		}
		v.State = s.loadUpdate(ctx)
	}
	s.renderUpdate(w, r, http.StatusOK, v)
}

// handleUpdateApply starts the confirmed update to the commit the
// administrator was shown.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	v := s.updateView(ctx)
	target := r.PostFormValue("target")
	switch {
	case !v.Configured:
		v.Message = "Updates are not set up."
	case r.PostFormValue("confirm") != "yes":
		v.Message = "Confirm the update first."
	case !v.Running:
		v.Message = "The updater on the host is not running: start it first."
	case !shaRe.MatchString(target) || !((len(v.State.Commits) > 0 && target == v.State.Remote) || (v.State.Rebuild() && target == v.State.Head)):
		v.Message = "Check for updates again: what you confirmed is no longer the latest check."
	default:
		u := v.State
		u.Status, u.Target, u.Log, u.Error, u.By = updApply, target, "", "", updateActor(ctx)
		if err := s.saveUpdate(ctx, u); err != nil {
			s.serverError(w, r, err)
			return
		}
		_ = s.store.AddEvent(ctx, 0, "warn", "settings.update",
			fmt.Sprintf("Copperforge update to %s (%d commit(s)) requested; it rebuilds and restarts", shortSHA(target), len(u.Commits)))
		v.State = s.loadUpdate(ctx)
	}
	s.renderUpdate(w, r, http.StatusOK, v)
}

// updateActor names who asked for a check or update.
func updateActor(ctx context.Context) string {
	if a, ok := store.ActorFrom(ctx); ok {
		return a.Name
	}
	return ""
}

// updaterAuth checks the updater's token.
func (s *Server) updaterAuth(w http.ResponseWriter, r *http.Request) bool {
	tok := s.cfg.UpdaterToken
	if tok == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get(updaterHeader)), []byte(tok)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	s.updaterSeen.Store(time.Now().Unix())
	return true
}

// handleUpdaterPoll hands the updater its next job, once.
func (s *Server) handleUpdaterPoll(w http.ResponseWriter, r *http.Request) {
	if !s.updaterAuth(w, r) {
		return
	}
	ctx := r.Context()
	u := s.loadUpdate(ctx)
	out := map[string]string{"action": "none"}
	switch u.Status {
	case updCheck:
		u.Status = updChecking
		out["action"] = "check"
	case updApply:
		u.Status = updUpdating
		out["action"], out["target"] = "update", u.Target
	default:
		writeJSONResponse(w, out)
		return
	}
	if err := s.saveUpdate(ctx, u); err != nil {
		http.Error(w, "save", http.StatusInternalServerError)
		return
	}
	writeJSONResponse(w, out)
}

func writeJSONResponse(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// updaterReport is what the updater posts.
type updaterReport struct {
	Phase   string         `json:"phase"` // checked | progress | done | failed
	Branch  string         `json:"branch"`
	Head    string         `json:"head"`
	Remote  string         `json:"remote"`
	Commits []updateCommit `json:"commits"`
	Dirty   []string       `json:"dirty"`
	Log     string         `json:"log"` // appended
	Error   string         `json:"error"`
}

// cleanLine keeps one line of untrusted text, valid UTF-8, capped.
func cleanLine(s string, max int) string {
	s = strings.ToValidUTF8(s, "?")
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

// handleUpdaterReport records the updater's progress.
func (s *Server) handleUpdaterReport(w http.ResponseWriter, r *http.Request) {
	if !s.updaterAuth(w, r) {
		return
	}
	var rep updaterReport
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rep); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	for _, h := range []string{rep.Head, rep.Remote} {
		if h != "" && !shaRe.MatchString(h) {
			http.Error(w, "invalid commit", http.StatusBadRequest)
			return
		}
	}
	if rep.Branch != "" && !refRe.MatchString(rep.Branch) {
		http.Error(w, "invalid branch", http.StatusBadRequest)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	u := s.loadUpdate(ctx)
	log := strings.ToValidUTF8(rep.Log, "?")
	switch rep.Phase {
	case "checked":
		if u.Status != updChecking {
			http.Error(w, "no check in progress", http.StatusConflict)
			return
		}
		u = updateState{Status: updChecked, Branch: rep.Branch, Head: rep.Head, Remote: rep.Remote, By: u.By, Built: u.Built}
		if u.Built == "" {
			// Before any update, the running image is taken to be the
			// checkout's commit.
			u.Built = rep.Head
		}
		for i, c := range rep.Commits {
			if i == maxUpdateCommit || !shaRe.MatchString(c.Hash) {
				break
			}
			u.Commits = append(u.Commits, updateCommit{Hash: c.Hash, Subject: cleanLine(c.Subject, 200)})
		}
		for i, d := range rep.Dirty {
			if i == maxUpdateDirty {
				break
			}
			u.Dirty = append(u.Dirty, cleanLine(d, 200))
		}
	case "progress":
		if u.Status != updUpdating {
			http.Error(w, "no update in progress", http.StatusConflict)
			return
		}
		u.Log += log
	case "done":
		if u.Status != updUpdating {
			http.Error(w, "no update in progress", http.StatusConflict)
			return
		}
		u.Status, u.Log, u.Head, u.Built = updDone, u.Log+log, rep.Head, rep.Head
		_ = s.store.AddEvent(ctx, 0, "info", "settings.update", "Copperforge was updated to "+shortSHA(rep.Head))
	case "failed":
		if u.Status != updUpdating && u.Status != updChecking {
			http.Error(w, "nothing in progress", http.StatusConflict)
			return
		}
		u.Status, u.Log, u.Error = updFailed, u.Log+log, cleanLine(rep.Error, 500)
		_ = s.store.AddEvent(ctx, 0, "error", "settings.update", "Copperforge update or check failed: "+u.Error)
	default:
		http.Error(w, "unknown phase", http.StatusBadRequest)
		return
	}
	if err := s.saveUpdate(ctx, u); err != nil {
		http.Error(w, "save", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
