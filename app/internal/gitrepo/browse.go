package gitrepo

import (
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Browsing the dev and prod branches (issue #172): one directory or file at
// a branch's tip, read from Copperforge's copy of the repository. Nothing
// here fetches or waits for the repository lock (ErrBusy).

// Limits on what the file browser shows.
const (
	MaxBrowseEntries = 2000       // directory entries listed
	MaxBrowseText    = 512 * 1024 // bytes of a text file shown (larger: download)
)

// BrowseEntry is one entry of a directory.
type BrowseEntry struct {
	Name   string
	Path   string // from the repository root
	Dir    bool
	Link   bool // a symbolic link
	Module bool // a submodule: nothing to open
	Size   int64
}

// BrowseView is a directory or a file at a branch's tip.
type BrowseView struct {
	Branch  string
	Commit  string // "" = the branch does not exist (yet)
	Subject string
	When    time.Time
	Path    string // "" = the root

	Entries []BrowseEntry // directories first; nil for a file
	Omitted int           // entries over MaxBrowseEntries

	IsFile bool
	Size   int64
	Text   string // the content when Shown
	Shown  bool   // a text file of at most MaxBrowseText
}

// Dir is the directory shown, or the one holding the file shown.
func (v BrowseView) Dir() string {
	if !v.IsFile {
		return v.Path
	}
	if d := path.Dir(v.Path); d != "." {
		return d
	}
	return ""
}

// branchCommit returns the tip commit of branch: the local branch, else
// origin's. The repository is nil when there is none; the commit is nil
// when the branch does not exist.
func (m *Manager) branchCommit(projectID int64, branch string) (*git.Repository, *object.Commit, error) {
	if err := validDefault(branch); err != nil {
		return nil, nil, err
	}
	unlock, ok := m.tryLock(projectID)
	if !ok {
		return nil, nil, ErrBusy
	}
	defer unlock()
	repo, h, err := m.defaultTip(projectID, branch)
	if err != nil || h.IsZero() {
		return repo, nil, err
	}
	c, err := repo.CommitObject(h)
	return repo, c, err
}

// findEntry returns the tree entry at name.
func findEntry(root *object.Tree, name string) (*object.TreeEntry, error) {
	e, err := root.FindEntry(name)
	if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, plumbing.ErrObjectNotFound) {
		return nil, ErrFileNotFound
	}
	return e, err
}

// Browse returns the directory or file at name ("" = the root) on the tip
// of branch, or ErrFileNotFound.
func (m *Manager) Browse(projectID int64, branch, name string) (BrowseView, error) {
	v := BrowseView{Branch: branch}
	name, err := CleanDir(name)
	if err != nil {
		return v, ErrFileNotFound
	}
	v.Path = name
	repo, c, err := m.branchCommit(projectID, branch)
	if err != nil {
		return v, err
	}
	if c == nil {
		if name != "" {
			return v, ErrFileNotFound
		}
		return v, nil
	}
	v.Commit, v.Subject, v.When = c.Hash.String(), firstLine(c.Message), c.Committer.When
	// Objects addressed by hash never change: no lock from here on.
	tree, err := c.Tree()
	if err != nil {
		return v, err
	}
	if name != "" {
		e, err := findEntry(tree, name)
		if err != nil {
			return v, err
		}
		switch e.Mode {
		case filemode.Dir:
			if tree, err = repo.TreeObject(e.Hash); err != nil {
				return v, err
			}
		case filemode.Submodule:
			return v, ErrFileNotFound
		default:
			return v, v.readFile(repo, e.Hash)
		}
	}
	var dirs, files []BrowseEntry
	for _, e := range tree.Entries {
		b := BrowseEntry{Name: e.Name, Path: path.Join(name, e.Name), Dir: e.Mode == filemode.Dir,
			Link: e.Mode == filemode.Symlink, Module: e.Mode == filemode.Submodule}
		switch {
		case len(dirs)+len(files) >= MaxBrowseEntries:
			v.Omitted++
		case b.Dir:
			dirs = append(dirs, b)
		default:
			if !b.Module {
				if b.Size, err = repo.Storer.EncodedObjectSize(e.Hash); err != nil {
					return v, fmt.Errorf("read %s: %w", b.Path, err)
				}
			}
			files = append(files, b)
		}
	}
	v.Entries = append(dirs, files...)
	return v, nil
}

// readFile fills in a file's size and, for text small enough, its content.
func (v *BrowseView) readFile(repo *git.Repository, h plumbing.Hash) error {
	b, err := repo.BlobObject(h)
	if err != nil {
		return err
	}
	v.IsFile, v.Size = true, b.Size
	if b.Size > MaxBrowseText {
		return nil
	}
	data, err := blobBytes(b)
	if err != nil {
		return err
	}
	if isText(data) {
		v.Text, v.Shown = string(data), true
	}
	return nil
}

// OpenFile opens the file at name on the tip of branch for a download and
// returns its size. The caller closes it.
func (m *Manager) OpenFile(projectID int64, branch, name string) (io.ReadCloser, int64, error) {
	name, err := CleanDir(name)
	if err != nil || name == "" {
		return nil, 0, ErrFileNotFound
	}
	repo, c, err := m.branchCommit(projectID, branch)
	if err != nil {
		return nil, 0, err
	}
	if c == nil {
		return nil, 0, ErrFileNotFound
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, 0, err
	}
	e, err := findEntry(tree, name)
	if err != nil {
		return nil, 0, err
	}
	if e.Mode == filemode.Dir || e.Mode == filemode.Submodule {
		return nil, 0, ErrFileNotFound
	}
	b, err := repo.BlobObject(e.Hash)
	if err != nil {
		return nil, 0, err
	}
	r, err := b.Reader()
	return r, b.Size, err
}

// UploadPath is the repository path of a file uploaded into dir ("" = the
// root), validated like every path Copperforge writes (CleanPath).
func UploadPath(dir, name string) (string, error) {
	d, err := CleanDir(dir)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\") {
		return "", fmt.Errorf("invalid file name %q", name)
	}
	return CleanPath(path.Join(d, name))
}
