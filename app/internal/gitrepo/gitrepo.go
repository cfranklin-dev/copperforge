// Package gitrepo keeps one git repository per project in the data volume and
// commits run output to it.
//
// A project with a remote URL gets a bare repository whose "origin" points at
// that remote; run branches are based on the remote's default branch and can
// be pushed back. A project without a remote gets a purely local repository
// that starts with a single README commit on its default branch.
//
// Everything is pure Go (go-git), so the distroless runtime image needs no git
// binary.
package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// BranchRefPrefix is the namespace of branches Copperforge writes. Pushes to
// these branches never trigger webhook runs (see the web package).
const BranchRefPrefix = "refs/heads/agentflow/"

// RunBranch returns the branch name used for a run.
func RunBranch(runID int64) string { return "agentflow/run-" + strconv.FormatInt(runID, 10) }

const remoteName = "origin"

// Remote describes where a project's repository lives and how to reach it.
type Remote struct {
	URL      string
	Username string // HTTPS user name (optional)
	Token    string // HTTPS access token or password
	SSHKey   string // PEM private key for ssh:// and scp-style URLs
	HostKey  string // pinned SSH host key ("host:port type base64"); empty = learn on first use
}

// Project is the repository-relevant part of a project.
type Project struct {
	ID            int64
	Name          string
	DefaultBranch string
	Remote        Remote
	// AllowPush lets a person push branches with Push. Nothing is ever
	// pushed automatically (issue #20).
	AllowPush bool
}

// File is one file to write in a commit.
type File struct {
	Name    string // file name inside Commit.Dir; no slashes
	Content []byte
}

// Commit describes the content of one run commit.
type Commit struct {
	Base    string // commit a new branch starts from ("" = the default branch)
	Branch  string // e.g. agentflow/run-42
	Dir     string // directory replaced wholesale, e.g. .agentflow/runs/42
	Files   []File
	Message string
}

// Result reports what Save, CommitChanges or Push did. Warnings describe
// non-fatal problems (the remote could not be fetched); the commit is still
// saved locally when Warning is set.
type Result struct {
	Branch  string
	Commit  string
	Changed bool // a new commit was created
	Pushed  bool
	Warning string
	// HostKey is set when an SSH host key was seen for the first time and
	// should be pinned for this project.
	HostKey string
}

// Status describes a project's repository for display.
type Status struct {
	Exists       bool
	Path         string
	Remote       string
	BaseRef      string // ref the next run branch will start from
	BaseCommit   string
	RunBranches  int
	LatestBranch string
	Busy         bool // another operation holds the repository; details omitted
}

// Manager owns the repositories under a root directory.
type Manager struct {
	root        string
	authorName  string
	authorEmail string
	now         func() time.Time

	mu    sync.Mutex
	locks map[int64]*sync.Mutex
}

// New returns a manager storing repositories in root.
func New(root, authorName, authorEmail string) *Manager {
	if authorName == "" {
		authorName = "Copperforge"
	}
	if authorEmail == "" {
		authorEmail = "copperforge@localhost"
	}
	return &Manager{root: root, authorName: authorName, authorEmail: authorEmail, now: time.Now, locks: map[int64]*sync.Mutex{}}
}

// Path returns the repository directory for a project.
func (m *Manager) Path(projectID int64) string {
	return filepath.Join(m.root, "project-"+strconv.FormatInt(projectID, 10)+".git")
}

// lock serialises all operations on one project's repository.
func (m *Manager) lock(projectID int64) func() {
	m.mu.Lock()
	l, ok := m.locks[projectID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[projectID] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (m *Manager) tryLock(projectID int64) (func(), bool) {
	m.mu.Lock()
	l, ok := m.locks[projectID]
	if !ok {
		l = &sync.Mutex{}
		m.locks[projectID] = l
	}
	m.mu.Unlock()
	if !l.TryLock() {
		return nil, false
	}
	return l.Unlock, true
}

// Remove deletes a project's repository from disk (the remote is untouched).
func (m *Manager) Remove(projectID int64) error {
	defer m.lock(projectID)()
	return os.RemoveAll(m.Path(projectID))
}

// open opens the project's bare repository, creating it if needed, and makes
// the "origin" remote match the project's URL.
func (m *Manager) open(p Project) (*git.Repository, error) {
	dir := m.Path(p.ID)
	repo, err := git.PlainOpen(dir)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		if err := os.MkdirAll(m.root, 0o750); err != nil {
			return nil, err
		}
		repo, err = git.PlainInit(dir, true)
		if err == nil {
			err = setHead(repo, p.DefaultBranch)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open repository: %w", err)
	}
	if err := syncRemote(repo, p.Remote.URL); err != nil {
		return nil, fmt.Errorf("configure remote: %w", err)
	}
	return repo, nil
}

func setHead(repo *git.Repository, branch string) error {
	return repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, plumbing.NewBranchReferenceName(branch)))
}

// syncRemote creates, updates or removes "origin". When the URL changes, the
// old remote-tracking refs are dropped so a new remote never receives another
// repository's history.
func syncRemote(repo *git.Repository, url string) error {
	r, err := repo.Remote(remoteName)
	switch {
	case errors.Is(err, git.ErrRemoteNotFound):
		r = nil
	case err != nil:
		return err
	}
	if r != nil && url != "" && len(r.Config().URLs) > 0 && r.Config().URLs[0] == url {
		return nil
	}
	if r != nil {
		if err := repo.DeleteRemote(remoteName); err != nil {
			return err
		}
		if err := removeRefs(repo, "refs/remotes/"+remoteName+"/"); err != nil {
			return err
		}
	}
	if url == "" {
		return nil
	}
	_, err = repo.CreateRemote(&gitconfig.RemoteConfig{
		Name:  remoteName,
		URLs:  []string{url},
		Fetch: []gitconfig.RefSpec{gitconfig.RefSpec("+refs/heads/*:refs/remotes/" + remoteName + "/*")},
	})
	return err
}

func removeRefs(repo *git.Repository, prefix string) error {
	refs, err := repo.References()
	if err != nil {
		return err
	}
	var names []plumbing.ReferenceName
	_ = refs.ForEach(func(r *plumbing.Reference) error {
		if strings.HasPrefix(r.Name().String(), prefix) {
			names = append(names, r.Name())
		}
		return nil
	})
	for _, n := range names {
		if err := repo.Storer.RemoveReference(n); err != nil {
			return err
		}
	}
	return nil
}

// fetch updates origin's default branch. It returns a warning instead of an
// error, so a run is still saved on the last fetched base when the remote is
// down. reached reports whether the remote answered.
func fetch(ctx context.Context, repo *git.Repository, p Project, a *authState) (warning string, reached bool) {
	if p.Remote.URL == "" {
		return "", true
	}
	auth, err := a.method()
	if err != nil {
		return err.Error(), false
	}
	branch := p.DefaultBranch
	opts := &git.FetchOptions{
		RemoteName: remoteName,
		RefSpecs:   []gitconfig.RefSpec{gitconfig.RefSpec("+refs/heads/" + branch + ":refs/remotes/" + remoteName + "/" + branch)},
		Auth:       auth,
		Tags:       git.NoTags,
	}
	if IsSSH(p.Remote.URL) {
		var release func()
		opts.ProxyOptions, release = sshDialOptions(ctx)
		defer release()
	}
	err = repo.FetchContext(ctx, opts)
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
		return "", true
	case errors.Is(err, transport.ErrEmptyRemoteRepository):
		return "", true // nothing to base on yet; the first push creates the repository's first branch
	case errors.Is(err, git.NoMatchingRefSpecError{}):
		return fmt.Sprintf("the remote has no branch %q; run branches start from an empty tree", branch), true
	}
	return "fetch from remote failed: " + a.scrub(strings.TrimSpace(err.Error())), false
}

// ErrNeverFetched means the project has a remote that has never been fetched
// successfully, so there is no base to put a run branch on. Nothing is
// committed; saving again after fixing the URL or credentials works.
var ErrNeverFetched = errors.New("the remote could not be fetched, so the run was not saved")

// base returns the commit a new run branch starts from. For a project with a
// remote that is remoteBase; without one it is the local default branch, and
// a local-only repository gets an initial README commit on first use.
func (m *Manager) base(repo *git.Repository, p Project) (plumbing.ReferenceName, plumbing.Hash, error) {
	if p.Remote.URL != "" {
		return remoteBase(repo, p)
	}
	name := plumbing.NewBranchReferenceName(p.DefaultBranch)
	ref, err := repo.Reference(name, true)
	if err == nil {
		return name, ref.Hash(), nil
	}
	if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return "", plumbing.ZeroHash, err
	}
	readme := fmt.Sprintf("# %s\n\nThis repository was created by Copperforge because the project has no remote.\n"+
		"Each workflow run is saved on its own branch named `agentflow/run-<id>`, with the\n"+
		"step outputs under `.agentflow/runs/<id>/`.\n", p.Name)
	blob, err := writeBlob(repo, []byte(readme))
	if err != nil {
		return "", plumbing.ZeroHash, err
	}
	tree, err := writeTree(repo, []object.TreeEntry{{Name: "README.md", Mode: filemode.Regular, Hash: blob}})
	if err != nil {
		return "", plumbing.ZeroHash, err
	}
	h, err := m.writeCommit(repo, tree, nil, "Initialize Copperforge repository for "+p.Name)
	if err != nil {
		return "", plumbing.ZeroHash, err
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(name, h)); err != nil {
		return "", plumbing.ZeroHash, err
	}
	return name, h, nil
}

// remoteBase returns the commit a new run branch of a project with a remote
// starts from: Copperforge's local default branch when it holds merges the
// remote lacks (ahead of origin/<default>, or both moved), so runs see what
// was merged before it is pushed (issue #191); otherwise origin/<default> as
// last fetched (the local branch is missing, behind or equal, or shares no
// history with the remote, being left from an earlier URL). Without a fetched
// remote branch it returns the zero hash, never the local branch alone: a
// remote that was never fetched must not get a branch with unrelated history.
// It only reads refs.
func remoteBase(repo *git.Repository, p Project) (plumbing.ReferenceName, plumbing.Hash, error) {
	origin := plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch)
	oref, err := repo.Reference(origin, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return "", plumbing.ZeroHash, nil
	}
	if err != nil {
		return "", plumbing.ZeroHash, err
	}
	local := plumbing.NewBranchReferenceName(p.DefaultBranch)
	lref, err := repo.Reference(local, true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return origin, oref.Hash(), nil
	}
	if err != nil {
		return "", plumbing.ZeroHash, err
	}
	behind, err := isAncestor(repo, lref.Hash(), oref.Hash())
	if err != nil || behind {
		return origin, oref.Hash(), err
	}
	related, err := haveCommonHistory(repo, lref.Hash(), oref.Hash())
	if err != nil || !related {
		return origin, oref.Hash(), err
	}
	return local, lref.Hash(), nil
}

// Save commits c to its branch (creating it from the project's base if it
// does not exist). It never pushes: pushing always needs a person's
// confirmation (see Push). Saving the same content twice creates no new
// commit, so it is safe to call again after a restart or a retry.
func (m *Manager) Save(ctx context.Context, p Project, c Commit) (Result, error) {
	if err := validBranch(c.Branch); err != nil {
		return Result{}, err
	}
	defer m.lock(p.ID)()
	res := Result{Branch: c.Branch}
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()

	var warnings []string
	w, reached := fetch(ctx, repo, p, a)
	if w != "" {
		warnings = append(warnings, w)
	}

	branchRef := plumbing.NewBranchReferenceName(c.Branch)
	var parent plumbing.Hash
	if ref, err := repo.Reference(branchRef, true); err == nil {
		parent = ref.Hash() // re-saving a run: add a commit on top of its branch
	} else if errors.Is(err, plumbing.ErrReferenceNotFound) && plumbing.IsHash(c.Base) {
		parent = plumbing.NewHash(c.Base)
	} else if errors.Is(err, plumbing.ErrReferenceNotFound) {
		if _, parent, err = m.base(repo, p); err != nil {
			return res, fmt.Errorf("find base commit: %w", err)
		}
		if parent.IsZero() && !reached {
			return res, fmt.Errorf("%w: %s", ErrNeverFetched, w)
		}
	} else {
		return res, err
	}

	var parentTree plumbing.Hash
	if !parent.IsZero() {
		pc, err := repo.CommitObject(parent)
		if err != nil {
			return res, fmt.Errorf("read base commit: %w", err)
		}
		parentTree = pc.TreeHash
	}
	tree, err := replaceDir(repo, parentTree, c.Dir, c.Files)
	if err != nil {
		return res, fmt.Errorf("build tree: %w", err)
	}

	head := parent
	if tree != parentTree || parent.IsZero() {
		var parents []plumbing.Hash
		if !parent.IsZero() {
			parents = []plumbing.Hash{parent}
		}
		if head, err = m.writeCommit(repo, tree, parents, c.Message); err != nil {
			return res, fmt.Errorf("write commit: %w", err)
		}
		if err := repo.Storer.SetReference(plumbing.NewHashReference(branchRef, head)); err != nil {
			return res, err
		}
		res.Changed = true
	}
	res.Commit = head.String()
	res.Warning = strings.Join(warnings, "; ")
	return res, nil
}

// ErrPushNotAllowed is returned when the project does not allow pushing.
var ErrPushNotAllowed = errors.New("pushing is turned off for this project")

// ErrNoRemote is returned when pushing a project without a remote.
var ErrNoRemote = errors.New("the project has no remote repository")

// Push sends an Copperforge branch to the project's remote. It is the only way
// anything reaches the remote, and it must only be called for an explicit,
// confirmed request from a person (issue #20). Pushes are never forced.
func (m *Manager) Push(ctx context.Context, p Project, branch string) (Result, error) {
	if err := validBranch(branch); err != nil {
		return Result{}, err
	}
	if !p.AllowPush {
		return Result{}, ErrPushNotAllowed
	}
	if p.Remote.URL == "" {
		return Result{}, ErrNoRemote
	}
	defer m.lock(p.ID)()
	res := Result{Branch: branch}
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return res, fmt.Errorf("branch %s: %w", branch, err)
	}
	res.Commit = ref.Hash().String()
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	if w := push(ctx, repo, p.Remote.URL, ref.Name(), a); w != "" {
		return res, errors.New(w)
	}
	res.Pushed = true
	return res, nil
}

func push(ctx context.Context, repo *git.Repository, url string, ref plumbing.ReferenceName, a *authState) string {
	auth, err := a.method()
	if err != nil {
		return err.Error()
	}
	opts := &git.PushOptions{
		RemoteName: remoteName,
		RefSpecs:   []gitconfig.RefSpec{gitconfig.RefSpec(ref.String() + ":" + ref.String())},
		Auth:       auth,
	}
	if IsSSH(url) {
		var release func()
		opts.ProxyOptions, release = sshDialOptions(ctx)
		defer release()
	}
	err = repo.PushContext(ctx, opts)
	if err == nil || errors.Is(err, git.NoErrAlreadyUpToDate) {
		return ""
	}
	return "push failed: " + a.scrub(err.Error())
}

// Check fetches from the remote (or prepares the local repository) and
// returns the repository status. It is used by the "Check repository" button.
func (m *Manager) Check(ctx context.Context, p Project) (Status, string, string, error) {
	unlock := m.lock(p.ID)
	repo, err := m.open(p)
	if err != nil {
		unlock()
		return Status{}, "", "", err
	}
	a := newAuthState(p.Remote)
	warning, _ := fetch(ctx, repo, p, a)
	if p.Remote.URL == "" {
		_, _, err = m.base(repo, p)
	}
	unlock()
	if err != nil {
		return Status{}, warning, a.learned, err
	}
	st, err := m.Status(p)
	return st, warning, a.learned, err
}

// Status describes the repository without touching the network. It never
// waits: while another operation holds the repository (a fetch or push can
// take minutes), it returns only the path with Busy set.
func (m *Manager) Status(p Project) (Status, error) {
	st := Status{Path: m.Path(p.ID), Remote: p.Remote.URL}
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		st.Busy = true
		return st, nil
	}
	defer unlock()
	repo, err := git.PlainOpen(st.Path)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	st.Exists = true
	if p.Remote.URL != "" {
		if n, h, err := remoteBase(repo, p); err != nil {
			return st, err
		} else if !h.IsZero() {
			st.BaseRef, st.BaseCommit = n.Short(), h.String()
		}
	} else if ref, err := repo.Reference(plumbing.NewBranchReferenceName(p.DefaultBranch), true); err == nil {
		st.BaseRef, st.BaseCommit = p.DefaultBranch, ref.Hash().String()
	}
	refs, err := repo.References()
	if err != nil {
		return st, err
	}
	var latest int64
	_ = refs.ForEach(func(r *plumbing.Reference) error {
		name := r.Name().String()
		if !strings.HasPrefix(name, BranchRefPrefix+"run-") {
			return nil
		}
		st.RunBranches++
		if n, err := strconv.ParseInt(strings.TrimPrefix(name, BranchRefPrefix+"run-"), 10, 64); err == nil && n > latest {
			latest, st.LatestBranch = n, r.Name().Short()
		}
		return nil
	})
	return st, nil
}

// ---- object helpers -----------------------------------------------------

func writeBlob(repo *git.Repository, content []byte) (plumbing.Hash, error) {
	obj := repo.Storer.NewEncodedObject()
	obj.SetType(plumbing.BlobObject)
	w, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(content); err != nil {
		w.Close()
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return repo.Storer.SetEncodedObject(obj)
}

func writeTree(repo *git.Repository, entries []object.TreeEntry) (plumbing.Hash, error) {
	sort.Sort(object.TreeEntrySorter(entries))
	t := &object.Tree{Entries: entries}
	obj := repo.Storer.NewEncodedObject()
	if err := t.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	return repo.Storer.SetEncodedObject(obj)
}

func (m *Manager) writeCommit(repo *git.Repository, tree plumbing.Hash, parents []plumbing.Hash, msg string) (plumbing.Hash, error) {
	sig := object.Signature{Name: m.authorName, Email: m.authorEmail, When: m.now()}
	c := &object.Commit{Author: sig, Committer: sig, Message: msg, TreeHash: tree, ParentHashes: parents}
	obj := repo.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	return repo.Storer.SetEncodedObject(obj)
}

// replaceDir returns a tree equal to base with the directory at dir replaced
// by exactly files. Missing parent directories are created.
func replaceDir(repo *git.Repository, base plumbing.Hash, dir string, files []File) (plumbing.Hash, error) {
	parts := strings.Split(path.Clean(dir), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || part == ".git" {
			return plumbing.ZeroHash, fmt.Errorf("invalid directory %q", dir)
		}
	}
	entries := make([]object.TreeEntry, 0, len(files))
	seen := map[string]bool{}
	for _, f := range files {
		if f.Name == "" || strings.ContainsAny(f.Name, "/\\\x00") || f.Name == "." || f.Name == ".." || seen[f.Name] {
			return plumbing.ZeroHash, fmt.Errorf("invalid file name %q", f.Name)
		}
		seen[f.Name] = true
		h, err := writeBlob(repo, f.Content)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		entries = append(entries, object.TreeEntry{Name: f.Name, Mode: filemode.Regular, Hash: h})
	}
	leaf, err := writeTree(repo, entries)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return setPath(repo, base, parts, leaf)
}

// setPath writes child at parts below the tree base and returns the new root.
func setPath(repo *git.Repository, base plumbing.Hash, parts []string, child plumbing.Hash) (plumbing.Hash, error) {
	var entries []object.TreeEntry
	var sub plumbing.Hash
	if !base.IsZero() {
		t, err := repo.TreeObject(base)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		for _, e := range t.Entries {
			if e.Name == parts[0] {
				if e.Mode == filemode.Dir {
					sub = e.Hash
				}
				continue // replaced below (a file in the way is overwritten)
			}
			entries = append(entries, e)
		}
	}
	h := child
	if len(parts) > 1 {
		var err error
		if h, err = setPath(repo, sub, parts[1:], child); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	entries = append(entries, object.TreeEntry{Name: parts[0], Mode: filemode.Dir, Hash: h})
	return writeTree(repo, entries)
}

// ReadFile returns a file from the tip of a branch (used by tests and the UI).
func (m *Manager) ReadFile(projectID int64, branch, name string) ([]byte, error) {
	defer m.lock(projectID)()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return nil, err
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return nil, err
	}
	c, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return nil, err
	}
	f, err := c.File(name)
	if err != nil {
		return nil, err
	}
	r, err := f.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func validBranch(b string) error {
	if !strings.HasPrefix("refs/heads/"+b, BranchRefPrefix) || strings.Contains(b, "..") || strings.ContainsAny(b, " ~^:?*[\\\x00") {
		return fmt.Errorf("invalid branch name %q", b)
	}
	return nil
}

// Root returns the directory holding the repositories.
func (m *Manager) Root() string { return m.root }

// Hold takes the project's repository lock, as every repository operation
// does, until the returned function is called. Backups (issue #124) copy a
// repository while holding it.
func (m *Manager) Hold(projectID int64) func() { return m.lock(projectID) }
