package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Files of the dev and prod branches (issue #172): the Branches tab's Dev
// and prod card links to a browser of each branch's current files, with a
// form that commits uploaded files straight to that branch.
//
// The branch is always named as dev or prod and resolved here, never taken
// from the request. File contents are repository data: text is shown
// escaped, everything else only as a download. An upload to dev is a change
// of the default branch like a merge (afterMerge). An upload to prod is a
// confirmed change of prod like Promote: it is pushed when the project
// allows pushing, and deployed, after the security review, when deployments
// are on.

// maxBranchUpload caps the files of one upload together. limitBody raises
// its usual 2 MiB for branchUploadPath. It stays below net/http's 32 MiB
// in-memory form limit, so nothing spools to the small /tmp.
const maxBranchUpload = 25 << 20

// branchUploadPath matches the upload endpoint.
var branchUploadPath = regexp.MustCompile(`^/projects/[0-9]+/branches/(dev|prod)/files$`)

// crumb is one link of the path above the listing.
type crumb struct{ Name, Path string }

// branchFilesView is the file browser's data.
type branchFilesView struct {
	Project store.Project
	Env     string // store.EnvDev or store.EnvProd
	Files   gitrepo.BrowseView
	Crumbs  []crumb // the directories above and including the shown path
	Parent  string
	Busy    bool
	Locked  bool // still being imported: no uploads
	Pushes  bool // an upload is pushed to the remote
	Deploys bool // an upload is deployed
	MaxMB   int
	// MaxBytes is MaxMB for the form's own size check.
	MaxBytes int
}

// branchFilesURL is the file browser at a path of an environment's branch.
func branchFilesURL(projectID int64, env, p string) string {
	u := "/projects/" + itoa64(projectID) + "/branches/" + env + "/files"
	if p != "" {
		u += "?path=" + url.QueryEscape(p)
	}
	return u
}

// branchOf reads the project, its deployment settings and the branch of the
// request's environment. ok is false when the response was written.
func (s *Server) branchOf(w http.ResponseWriter, r *http.Request) (p store.Project, cfg store.DeployConfig, env, branch string, ok bool) {
	id, valid := pathID(r, "id")
	env = r.PathValue("env")
	if !valid || (env != store.EnvDev && env != store.EnvProd) {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if cfg, err = s.store.GetDeployConfig(r.Context(), p.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	branch = p.DefaultBranch
	if env == store.EnvProd {
		branch = cfg.ProdBranch
	}
	return p, cfg, env, branch, true
}

// handleBranchFiles shows a directory or file of the dev or prod branch.
func (s *Server) handleBranchFiles(w http.ResponseWriter, r *http.Request) {
	p, cfg, env, branch, ok := s.branchOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	v := branchFilesView{Project: p, Env: env, Locked: s.store.ImportLocked(ctx, p.ID), MaxMB: maxBranchUpload >> 20, MaxBytes: maxBranchUpload}
	if env == store.EnvProd {
		v.Pushes = p.RepoURL != "" && p.GitPush
		v.Deploys = s.deploymentsOn(ctx, cfg)
	} else {
		v.Pushes = autoSyncOn(p)
		v.Deploys = s.deploymentsOn(ctx, cfg) && cfg.DevNodeID != 0
	}
	var err error
	v.Files, err = s.repos.Manager().Browse(p.ID, branch, r.URL.Query().Get("path"))
	switch {
	case errors.Is(err, gitrepo.ErrBusy):
		v.Busy = true
	case errors.Is(err, gitrepo.ErrFileNotFound):
		s.errorPage(w, r, http.StatusNotFound, "This file or folder is not on "+branch+".")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	if v.Files.Path != "" {
		at := ""
		for _, part := range strings.Split(v.Files.Path, "/") {
			at = path.Join(at, part)
			v.Crumbs = append(v.Crumbs, crumb{part, at})
		}
		if n := len(v.Crumbs); n > 1 {
			v.Parent = v.Crumbs[n-2].Path
		}
	}
	s.page(w, r, http.StatusOK, "branch_files", "projects", branch+" files · "+p.Name, v)
}

// handleBranchFileRaw downloads one file. It is always an attachment:
// repository files never render in the app's origin.
func (s *Server) handleBranchFileRaw(w http.ResponseWriter, r *http.Request) {
	p, _, _, branch, ok := s.branchOf(w, r)
	if !ok {
		return
	}
	name := r.URL.Query().Get("path")
	f, size, err := s.repos.Manager().OpenFile(p.ID, branch, name)
	switch {
	case errors.Is(err, gitrepo.ErrBusy):
		w.Header().Set("Retry-After", "5")
		s.errorPage(w, r, http.StatusServiceUnavailable, "The repository is busy. Try again in a moment.")
		return
	case errors.Is(err, gitrepo.ErrFileNotFound):
		s.notFound(w, r)
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	defer f.Close()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(name)})
	if disposition == "" {
		disposition = "attachment"
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", disposition)
	h.Set("Content-Length", strconv.FormatInt(size, 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, f)
}

// readBranchUpload reads the posted files as changes below the posted
// folder. The message is for the person when something is wrong with them.
func readBranchUpload(r *http.Request) (dir string, changes []gitrepo.Change, problem string) {
	tooBig := fmt.Sprintf("One upload can hold at most %d MB.", maxBranchUpload>>20)
	if err := r.ParseMultipartForm(maxBranchUpload + 1<<20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "", nil, tooBig
		}
		return "", nil, "The upload could not be read."
	}
	dir, err := gitrepo.CleanDir(r.PostFormValue("dir"))
	if err != nil {
		return "", nil, "The folder is not valid: " + err.Error() + "."
	}
	total := 0
	for _, fh := range r.MultipartForm.File["files"] {
		if fh.Filename == "" && fh.Size == 0 {
			continue // the empty part browsers send when no file is chosen
		}
		name, err := gitrepo.UploadPath(dir, fh.Filename)
		if err != nil {
			return dir, nil, "A file cannot be uploaded: " + err.Error() + "."
		}
		f, err := fh.Open()
		if err != nil {
			return dir, nil, name + " could not be read."
		}
		data, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			return dir, nil, name + " could not be read."
		}
		if total += len(data); total > maxBranchUpload {
			return dir, nil, tooBig
		}
		changes = append(changes, gitrepo.Change{Path: name, Content: data})
	}
	if len(changes) == 0 {
		return dir, nil, "Choose at least one file."
	}
	return dir, changes, ""
}

// uploadMessage is the commit message of an upload.
func uploadMessage(changes []gitrepo.Change) string {
	if len(changes) == 1 {
		return "chore: upload " + changes[0].Path
	}
	var b strings.Builder
	fmt.Fprintf(&b, "chore: upload %d files\n\n", len(changes))
	for _, c := range changes {
		b.WriteString("- " + c.Path + "\n")
	}
	return b.String()
}

// handleBranchUpload commits uploaded files to the dev or prod branch after
// a person confirmed it, then starts what a change of that branch starts.
func (s *Server) handleBranchUpload(w http.ResponseWriter, r *http.Request) {
	p, cfg, env, branch, ok := s.branchOf(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	// Parse first: an upload over the limit has no readable fields.
	dir, changes, problem := readBranchUpload(r)
	back := branchFilesURL(p.ID, env, "")
	if problem != "" {
		s.setFlash(w, r, "error", problem+" Nothing was uploaded.")
		s.redirect(w, r, back)
		return
	}
	if !s.confirmed(w, r, "Uploading") {
		return
	}
	if s.store.ImportLocked(ctx, p.ID) {
		// Issue #170: only verified work reaches an importing project's branches.
		s.setFlash(w, r, "error", "The project is still being imported: confirm the import before uploading files.")
		s.redirect(w, r, importURL(p.ID))
		return
	}
	what := changes[0].Path
	if len(changes) > 1 {
		what = fmt.Sprintf("%d uploaded files", len(changes))
	} else {
		what = "the uploaded file " + what
	}
	var res gitrepo.MergeResult
	var err error
	if env == store.EnvProd {
		res, err = s.repos.CommitProd(ctx, p.ID, branch, changes, uploadMessage(changes), what)
	} else {
		res, err = s.repos.CommitDefault(ctx, p.ID, changes, uploadMessage(changes), what)
	}
	var conflict *gitrepo.ConflictError
	switch {
	case errors.Is(err, gitrepo.ErrNoProdBranch):
		s.setFlash(w, r, "error", branch+" does not exist yet: promote "+p.DefaultBranch+" first. Nothing was uploaded.")
		s.redirect(w, r, back)
		return
	case errors.As(err, &conflict):
		s.setFlash(w, r, "error", "The remote's "+branch+" has commits that conflict with Copperforge's copy ("+strings.TrimSuffix(conflict.Error(), "; nothing was merged")+"). Nothing was uploaded.")
		s.redirect(w, r, back)
		return
	case err != nil:
		s.setFlash(w, r, "error", "Nothing was uploaded: "+err.Error())
		s.redirect(w, r, back)
		return
	}
	// The folder exists now, so it can be shown.
	back = branchFilesURL(p.ID, env, dir)
	if !res.Changed {
		s.setFlash(w, r, "ok", "Nothing to commit: "+branch+" already has these files with the same content.")
		s.redirect(w, r, back)
		return
	}
	msg := fmt.Sprintf("Committed %s to %s (%s).", what, branch, shortSHA(res.Commit))
	if env == store.EnvProd {
		s.afterProdUpload(ctx, w, r, p, cfg, res, msg, back)
		return
	}
	if p.RepoURL != "" && !autoSyncOn(p) {
		msg += " It is only in Copperforge's copy until you push " + branch + "."
	}
	if note := s.afterMerge(ctx, p.ID, what, ""); note != "" {
		msg += " " + note
	}
	kind := "ok"
	if res.Warning != "" {
		kind, msg = "warn", msg+" Warning: "+res.Warning
	}
	s.setFlash(w, r, kind, msg)
	s.redirect(w, r, back)
}

// afterProdUpload reports an upload to prod and deploys the new commit when
// deployments are on, as a promotion does. The deployment is reviewed like
// every prod deployment a person starts.
func (s *Server) afterProdUpload(ctx context.Context, w http.ResponseWriter, r *http.Request, p store.Project, cfg store.DeployConfig, res gitrepo.MergeResult, msg, back string) {
	kind := "ok"
	if res.Pushed {
		msg += " Pushed " + cfg.ProdBranch + " to the remote."
	}
	if res.Warning != "" {
		kind, msg = "warn", msg+" Warning: "+res.Warning
	}
	if !s.deploymentsOn(ctx, cfg) {
		s.setFlash(w, r, kind, msg+" Deployments are off, so nothing was deployed.")
		s.redirect(w, r, back)
		return
	}
	id, err := s.startDeployment(ctx, p, cfg, res.Commit, store.TriggerManual, store.EnvProd)
	switch {
	case errors.Is(err, store.ErrConflict):
		s.setFlash(w, r, "warn", msg+" Another deployment is still running; deploy prod from the Deploy tab when it has finished.")
		s.redirect(w, r, back)
	case errors.Is(err, store.ErrEnvOff):
		s.setFlash(w, r, "warn", msg+" "+prodOffNote)
		s.redirect(w, r, back)
	case err != nil:
		s.setFlash(w, r, "error", msg+" Starting the deployment failed: "+err.Error())
		s.redirect(w, r, back)
	default:
		s.setFlash(w, r, kind, msg+" Deploying it now.")
		s.redirect(w, r, "/deployments/"+itoa64(id))
	}
}
