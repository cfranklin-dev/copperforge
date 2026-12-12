package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// ---- Importing an existing repository as a project (issue #16) ----------

// importFormExtra carries non-field state into the import form.
type importFormExtra struct {
	HasAPIKey bool
	ModelName string
}

func (s *Server) importForm(ctx context.Context, f formData) formData {
	key, _ := s.APIKey(ctx)
	f.Extra = importFormExtra{HasAPIKey: key != "", ModelName: importModelName}
	return f
}

func (s *Server) handleProjectImportForm(w http.ResponseWriter, r *http.Request) {
	f := s.importForm(r.Context(), formData{Values: url.Values{"git_push": {"on"}}, Errors: formErrors{}})
	s.page(w, r, http.StatusOK, "project_import", "projects", "Import repository", f)
}

// repoNameFromURL derives a project name from a repository URL
// ("https://host/org/shop.git" -> "shop").
func repoNameFromURL(raw string) string {
	s := strings.TrimSpace(raw)
	if u, err := url.Parse(s); err == nil && u.Path != "" && u.Host != "" {
		s = u.Path
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	if i := strings.LastIndexAny(s, "/:"); i >= 0 {
		s = s[i+1:]
	}
	return strings.TrimSpace(s)
}

// handleProjectImport creates a project for an existing repository, then
// connects to it to detect the default branch and read its documentation.
// The project is kept when connecting fails (an SSH remote needs the deploy
// key that only exists once the project does), so the import can be finished
// from the project page.
func (s *Server) handleProjectImport(w http.ResponseWriter, r *http.Request) {
	f := newForm(r)
	repoURL := strings.TrimSpace(f.Get("repo_url"))
	if strings.TrimSpace(f.Get("name")) == "" {
		f.Values.Set("name", repoNameFromURL(repoURL))
	}
	// Placeholder until the remote says which branch is its default.
	f.Values.Set("default_branch", "main")
	p, token := parseProject(f)
	if repoURL == "" {
		f.Errors["repo_url"] = "Enter the URL of the repository to import."
	}
	if f.Errors.any() {
		s.page(w, r, http.StatusUnprocessableEntity, "project_import", "projects", "Import repository", s.importForm(r.Context(), f))
		return
	}
	id, err := s.store.CreateProject(r.Context(), p)
	if errors.Is(err, store.ErrConflict) {
		f.Errors["name"] = "A project with this name already exists; enter another name."
		s.page(w, r, http.StatusUnprocessableEntity, "project_import", "projects", "Import repository", s.importForm(r.Context(), f))
		return
	}
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if err := s.saveProjectCredentials(r.Context(), id, p, token, false); err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(r.Context(), id, "info", "project.imported", "Project \""+p.Name+"\" created from "+p.RepoURL)
	s.seedProjectWorkflows(r.Context(), id)
	s.connectImport(w, r, id)
}

// connectImport locks a newly created project in the import wizard (issue
// #170), reads its repository and sends the administrator to the import
// page: to analyze it, or, when it could not be read, to fix access first.
func (s *Server) connectImport(w http.ResponseWriter, r *http.Request, id int64) {
	if err := s.beginImport(r.Context(), id); err != nil {
		s.serverError(w, r, err)
		return
	}
	msg, warning, err := s.importProject(r.Context(), id, false)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if warning != "" {
		s.setFlash(w, r, "warn", "Project created, but the repository could not be read yet. "+warning)
	} else {
		_, _ = s.store.SetImportPhase(r.Context(), id, store.ImportQuestions, store.ImportConnect)
		s.setFlash(w, r, "ok", msg+" Next: analyze it for Copperforge.")
	}
	s.redirect(w, r, importURL(id))
}

// handleRepoImport re-reads the repository from the project page: it keeps
// the default branch when the remote still has it and only fills an empty
// description or context.
func (s *Server) handleRepoImport(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if p.RepoURL == "" {
		s.setFlash(w, r, "error", "Set a repository URL first.")
	} else {
		msg, warning, err := s.importProject(r.Context(), id, true)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if warning != "" {
			s.setFlash(w, r, "error", "Repository could not be read: "+warning)
		} else {
			s.setFlash(w, r, "ok", msg)
		}
	}
	// A full reload: the description and context above the panel may change.
	s.redirect(w, r, "/projects/"+strconv.FormatInt(id, 10))
}

// importProject reads the project's remote and updates the project: default
// branch, and description and context when they are empty. Connection
// problems are returned as a warning.
func (s *Server) importProject(ctx context.Context, id int64, keepBranch bool) (msg, warning string, err error) {
	p, proj, err := s.repos.LoadProject(ctx, id)
	if err != nil {
		return "", "", err
	}
	tctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	imp, hostKey, ierr := s.repos.Manager().Import(tctx, proj, keepBranch)
	s.repos.PinHostKey(context.WithoutCancel(ctx), id, hostKey)
	if ierr != nil {
		warning = ierr.Error()
		warning = strings.ToUpper(warning[:1]) + warning[1:] + "."
		if gitrepo.IsSSH(p.RepoURL) {
			warning += " Add the deploy key shown below to the repository on your git server, then click \"Import from repository\"."
		} else {
			warning += " Check the URL and access token, then click \"Import from repository\"."
		}
		return "", warning, nil
	}

	var filled []string
	oldBranch := p.DefaultBranch
	p.DefaultBranch = imp.DefaultBranch
	if p.Description == "" && imp.Description != "" {
		p.Description = imp.Description
		filled = append(filled, "description")
	}
	if p.Context == "" && imp.Context != "" {
		p.Context = imp.Context
		filled = append(filled, "context")
	}
	if p.DefaultBranch != oldBranch || len(filled) > 0 {
		if err := s.store.UpdateProject(ctx, p); err != nil {
			return "", "", err
		}
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "project.repo_imported",
		fmt.Sprintf("Read %s for project \"%s\" (branch %s)", p.RepoURL, p.Name, p.DefaultBranch))

	if imp.Empty {
		return "Connected; the repository is empty, so the first run branch will start it.", "", nil
	}
	msg = fmt.Sprintf("Imported %s: run branches start from %s at %s.", p.Name, imp.DefaultBranch, shortSHA(imp.Commit))
	switch {
	case len(imp.Files) == 0:
		msg += " No README or AGENTS.md was found; add project context by hand."
	case len(filled) > 0:
		msg += fmt.Sprintf(" Filled the %s from %s.", strings.Join(filled, " and "), strings.Join(imp.Files, ", "))
	default:
		msg += " The existing description and context were kept."
	}
	return msg, "", nil
}
