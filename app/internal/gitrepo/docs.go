package gitrepo

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Project documentation (issue #105): the Coder keeps Markdown files
// in a fixed directory of the project repository, and the project's Docs
// tab shows them as they are on Copperforge's copy of the default branch.

// MaxDocFile caps how much of one documentation file the Docs tab reads.
const MaxDocFile = 512 << 10

// validDefault checks a project's default branch name before it is used in
// a reference name.
func validDefault(b string) error {
	if b == "" || strings.Contains(b, "..") || strings.HasPrefix(b, "/") || strings.ContainsAny(b, " ~^:?*[\\\x00") {
		return fmt.Errorf("invalid branch name %q", b)
	}
	return nil
}

// defaultTip returns the local default branch's tip, or origin's when the
// local branch does not exist yet (it is created by the first merge); zero
// for an empty or missing repository. The caller holds the project lock.
func (m *Manager) defaultTip(projectID int64, branch string) (*git.Repository, plumbing.Hash, error) {
	repo, err := git.PlainOpen(m.Path(projectID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return nil, plumbing.ZeroHash, nil
	}
	if err != nil {
		return nil, plumbing.ZeroHash, err
	}
	for _, name := range []plumbing.ReferenceName{plumbing.NewBranchReferenceName(branch), plumbing.NewRemoteReferenceName(remoteName, branch)} {
		ref, err := repo.Reference(name, true)
		if err == nil {
			return repo, ref.Hash(), nil
		}
		if !errors.Is(err, plumbing.ErrReferenceNotFound) {
			return nil, plumbing.ZeroHash, err
		}
	}
	return repo, plumbing.ZeroHash, nil
}

// DefaultTip returns the commit Copperforge's copy of the default branch
// points at ("" when there is none yet). Docs runs pin their repository
// base to it, so they document what has been merged locally even before it
// is pushed.
func (m *Manager) DefaultTip(projectID int64, branch string) (string, error) {
	if err := validDefault(branch); err != nil {
		return "", err
	}
	defer m.lock(projectID)()
	_, h, err := m.defaultTip(projectID, branch)
	if err != nil || h.IsZero() {
		return "", err
	}
	return h.String(), nil
}

// DocFile is one documentation file read for the Docs tab.
type DocFile struct {
	Path      string
	Content   []byte // nil when the file does not exist
	Truncated bool   // longer than MaxDocFile
}

// ReadDocs reads files from the tip of the default branch (see DefaultTip)
// for the Docs tab. It does not wait for the repository: when a run or
// merge holds it, it returns ErrBusy. commit is "" for an empty repository.
func (m *Manager) ReadDocs(projectID int64, branch string, paths []string) (commit string, files []DocFile, err error) {
	if err := validDefault(branch); err != nil {
		return "", nil, err
	}
	unlock, ok := m.tryLock(projectID)
	if !ok {
		return "", nil, ErrBusy
	}
	defer unlock()
	repo, h, err := m.defaultTip(projectID, branch)
	if err != nil || h.IsZero() {
		return "", nil, err
	}
	c, err := repo.CommitObject(h)
	if err != nil {
		return "", nil, err
	}
	tree, err := c.Tree()
	if err != nil {
		return "", nil, err
	}
	for _, p := range paths {
		df := DocFile{Path: p}
		f, err := tree.File(p)
		switch {
		case errors.Is(err, object.ErrFileNotFound), errors.Is(err, object.ErrDirectoryNotFound), errors.Is(err, object.ErrEntryNotFound):
			files = append(files, df)
			continue
		case err != nil:
			return "", nil, err
		}
		r, err := f.Reader()
		if err != nil {
			return "", nil, err
		}
		b, err := io.ReadAll(io.LimitReader(r, MaxDocFile+1))
		r.Close()
		if err != nil {
			return "", nil, fmt.Errorf("read %s: %w", p, err)
		}
		if len(b) > MaxDocFile {
			b, df.Truncated = b[:MaxDocFile], true
		}
		if b == nil {
			b = []byte{}
		}
		df.Content = b
		files = append(files, df)
	}
	return h.String(), files, nil
}

// SameButRecords reports whether commit b's tree differs from commit a's
// only under RecordsDir (run records): the import wizard (issue #170)
// merges a run branch whose tip adds only its records to the verified
// commit. Unknown commits return an error.
func (m *Manager) SameButRecords(projectID int64, a, b string) (bool, error) {
	if a == b {
		return true, nil
	}
	defer m.lock(projectID)()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return false, err
	}
	trees := make([]*object.Tree, 2)
	for i, h := range []string{a, b} {
		if !plumbing.IsHash(h) {
			return false, fmt.Errorf("invalid commit %q", h)
		}
		c, err := repo.CommitObject(plumbing.NewHash(h))
		if err != nil {
			return false, err
		}
		if trees[i], err = c.Tree(); err != nil {
			return false, err
		}
	}
	ch, err := changesSince(trees[0], trees[1])
	if err != nil {
		return false, err
	}
	for path := range ch {
		if !strings.HasPrefix(path, RecordsDir) {
			return false, nil
		}
	}
	return true, nil
}
