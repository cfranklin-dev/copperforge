package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// runAction wraps the shared lookup and response handling for run controls.
func (s *Server) runAction(w http.ResponseWriter, r *http.Request, act func(id int64) (string, error), reload bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	if _, err := s.store.GetRun(r.Context(), id); err != nil {
		s.storeError(w, r, err)
		return
	}
	msg, err := act(id)
	if errors.Is(err, store.ErrInvalidState) {
		s.errorPage(w, r, http.StatusConflict, "The run's state changed; refresh the page.")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if reload || !wantsFragment(r) {
		// A full reload re-attaches the live event stream.
		s.setFlash(w, r, "ok", msg)
		s.redirect(w, r, fmt.Sprintf("/runs/%d", id))
		return
	}
	v, err := s.runView(r, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.toast(w, msg)
	s.fragment(w, r, http.StatusOK, "run", "run-panel", v)
}

func (s *Server) handleRunCancel(w http.ResponseWriter, r *http.Request) {
	s.runAction(w, r, func(id int64) (string, error) {
		ok, err := s.engine.Cancel(r.Context(), id)
		if err != nil {
			return "", err
		}
		if !ok {
			return "", store.ErrInvalidState
		}
		return "Run canceled.", nil
	}, false)
}

func (s *Server) handleRunApprove(w http.ResponseWriter, r *http.Request) {
	s.runAction(w, r, func(id int64) (string, error) {
		return "Step approved; the run will continue.", s.engine.Approve(r.Context(), id)
	}, false)
}

func (s *Server) handleRunReject(w http.ResponseWriter, r *http.Request) {
	reason := strings.TrimSpace(r.PostFormValue("reason")) // typed in the confirmation popup (js/confirm.js)
	if len([]rune(reason)) > 1000 {
		reason = string([]rune(reason)[:1000])
	}
	s.runAction(w, r, func(id int64) (string, error) {
		return "Step rejected; the run was stopped.", s.engine.Reject(r.Context(), id, reason)
	}, false)
}

func (s *Server) handleRunRetry(w http.ResponseWriter, r *http.Request) {
	s.runAction(w, r, func(id int64) (string, error) {
		return "Run re-queued from its first unfinished step. Uncommitted changes are kept.", s.engine.Retry(r.Context(), id)
	}, true)
}

// handleRunSave commits a finished run to the project repository again, for
// example after fixing the remote's credentials.
func (s *Server) handleRunSave(w http.ResponseWriter, r *http.Request) {
	s.runAction(w, r, func(id int64) (string, error) {
		g, err := s.repos.SaveRun(r.Context(), id)
		switch {
		case errors.Is(err, gitrepo.ErrRunActive):
			return "", store.ErrInvalidState
		case errors.Is(err, gitrepo.ErrNothingToSave):
			return "Nothing to save: no step produced output.", nil
		case err != nil, g.Error != "":
			return "Saving to the repository had problems; see the run.", nil
		}
		return "Saved to " + g.Branch + ".", nil
	}, false)
}

// handleRunPush pushes a run's branch to the project's remote. Pushing always
// needs a person (issue #20): the request must carry confirm=yes, which only
// the run page's confirmed Push button sends.
func (s *Server) handleRunPush(w http.ResponseWriter, r *http.Request) {
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Pushing needs confirmation: use the Push button on the run page.")
		return
	}
	s.runAction(w, r, func(id int64) (string, error) {
		g, err := s.repos.PushRun(r.Context(), id)
		switch {
		case errors.Is(err, gitrepo.ErrRunActive):
			return "", store.ErrInvalidState
		case err != nil:
			return "Push failed: " + err.Error(), nil
		}
		return "Pushed " + g.Branch + " to the remote.", nil
	}, false)
}

// handleRunDropChange discards one pending repository change while the run
// waits for approval (issue #93), so its commit step commits the rest.
func (s *Server) handleRunDropChange(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimSpace(r.PostFormValue("path"))
	s.runAction(w, r, func(id int64) (string, error) {
		if err := s.store.DropPendingChange(r.Context(), id, path); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return "", store.ErrInvalidState // already dropped or committed
			}
			return "", err
		}
		_ = s.store.AddEvent(r.Context(), id, "info", "run.change_dropped", fmt.Sprintf("Pending change of %s dropped from run #%d", path, id))
		return "Change to " + path + " dropped.", nil
	}, false)
}
