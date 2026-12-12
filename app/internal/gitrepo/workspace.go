package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Repository file access for model tools (issue #23). Everything works on git
// objects in the bare repository: the runtime image has no git binary and no
// writable checkout. Each call takes the project lock only for its own
// duration, never across a model request.

// Limits on files read and written through tools.
const (
	MaxToolFile = 1 << 20 // bytes per file written or read
	maxPathLen  = 400
)

// ErrFileNotFound is returned when a path does not exist at a commit.
var ErrFileNotFound = errors.New("file not found")

// ErrNotText is returned for files that are not valid UTF-8 text.
var ErrNotText = errors.New("not a UTF-8 text file")

// CleanPath validates a repository-relative file path from a model and
// returns its canonical form. It rejects absolute paths, "..", ".git"
// segments, control characters and Copperforge's own .agentflow directory.
func CleanPath(p string) (string, error) {
	p = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), "./"))
	if p == "" {
		return "", errors.New("empty path")
	}
	if len(p) > maxPathLen {
		return "", errors.New("path too long")
	}
	if strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || !utf8.ValidString(p) {
		return "", fmt.Errorf("invalid path %q: use a relative path with forward slashes", p)
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid path %q", p)
		}
	}
	clean := path.Clean(p)
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return "", fmt.Errorf("invalid path %q", p)
		}
	}
	if clean == ".agentflow" || strings.HasPrefix(clean, ".agentflow/") {
		return "", errors.New("the .agentflow directory is managed by Copperforge and cannot be changed")
	}
	return clean, nil
}

// CleanDir is CleanPath for a directory; "" and "." mean the root.
func CleanDir(d string) (string, error) {
	d = strings.Trim(strings.TrimSpace(d), "/")
	if d == "" || d == "." {
		return "", nil
	}
	clean := path.Clean(d)
	for _, part := range strings.Split(clean, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return "", fmt.Errorf("invalid directory %q", d)
		}
	}
	return clean, nil
}

// Change is a file write (Deleted false) or deletion to apply in a commit.
type Change struct {
	Path    string
	Content []byte
	Deleted bool
}

// Resolved is the commit tools read from.
type Resolved struct {
	Commit  string // "" = empty tree (a remote without the default branch)
	Warning string // non-fatal problem, e.g. the remote could not be fetched
	HostKey string // newly learned SSH host key to pin
	Branch  bool   // Commit is the tip of the requested branch
}

// Resolve returns the commit a tool session reads from: the tip of branch
// when it exists, else pinned (a base chosen earlier) when set, else the
// project's base after a fetch. A remote that has never been fetched is an
// error, so tools never read unrelated history.
func (m *Manager) Resolve(ctx context.Context, p Project, branch, pinned string) (Resolved, error) {
	if err := validBranch(branch); err != nil {
		return Resolved{}, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return Resolved{}, err
	}
	if ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true); err == nil {
		return Resolved{Commit: ref.Hash().String(), Branch: true}, nil
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return Resolved{}, err
	}
	if pinned != "" {
		if _, err := repo.CommitObject(plumbing.NewHash(pinned)); err == nil {
			return Resolved{Commit: pinned}, nil
		}
	}
	a := newAuthState(p.Remote)
	res := Resolved{}
	w, reached := fetch(ctx, repo, p, a)
	res.Warning, res.HostKey = w, a.learned
	_, h, err := m.base(repo, p)
	if err != nil {
		return res, fmt.Errorf("find base commit: %w", err)
	}
	if h.IsZero() && !reached {
		return res, fmt.Errorf("%w: %s", ErrNeverFetched, w)
	}
	if !h.IsZero() {
		res.Commit = h.String()
	}
	return res, nil
}

// treeAt returns the root tree of commit, or nil for the empty tree.
func treeAt(repo *git.Repository, commit string) (*object.Tree, error) {
	if commit == "" {
		return nil, nil
	}
	c, err := repo.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return nil, fmt.Errorf("read commit: %w", err)
	}
	return c.Tree()
}

// ListAt returns the paths of all files below dir ("" = root) at commit,
// sorted.
func (m *Manager) ListAt(projectID int64, commit, dir string) ([]string, error) {
	defer m.lock(projectID)()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return nil, err
	}
	tree, err := treeAt(repo, commit)
	if err != nil || tree == nil {
		return nil, err
	}
	if dir != "" {
		if tree, err = tree.Tree(dir); err != nil {
			if errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, object.ErrEntryNotFound) {
				return nil, nil
			}
			return nil, err
		}
	}
	var out []string
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if !entry.Mode.IsFile() {
			continue
		}
		if dir != "" {
			name = dir + "/" + name
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// ReadAt returns a file's content at commit.
func (m *Manager) ReadAt(projectID int64, commit, name string) ([]byte, error) {
	defer m.lock(projectID)()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return nil, err
	}
	tree, err := treeAt(repo, commit)
	if err != nil {
		return nil, err
	}
	if tree == nil {
		return nil, ErrFileNotFound
	}
	f, err := tree.File(name)
	if errors.Is(err, object.ErrFileNotFound) || errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, object.ErrEntryNotFound) {
		return nil, ErrFileNotFound
	}
	if err != nil {
		return nil, err
	}
	if f.Size > MaxToolFile {
		return nil, fmt.Errorf("file is too large (%d bytes, limit %d)", f.Size, MaxToolFile)
	}
	r, err := f.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// CommitChanges commits changes to branch: on top of its tip when it exists,
// else on base ("" = an orphan commit). It never pushes. Identical content
// creates no commit.
func (m *Manager) CommitChanges(ctx context.Context, p Project, branch, base string, changes []Change, msg string) (Result, error) {
	if err := validBranch(branch); err != nil {
		return Result{}, err
	}
	for i, c := range changes {
		clean, err := CleanPath(c.Path)
		if err != nil {
			return Result{}, err
		}
		changes[i].Path = clean
	}
	defer m.lock(p.ID)()
	res := Result{Branch: branch}
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	branchRef := plumbing.NewBranchReferenceName(branch)
	parent := plumbing.ZeroHash
	if ref, err := repo.Reference(branchRef, true); err == nil {
		parent = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return res, err
	} else if base != "" {
		parent = plumbing.NewHash(base)
	}
	var tree plumbing.Hash
	if !parent.IsZero() {
		pc, err := repo.CommitObject(parent)
		if err != nil {
			return res, fmt.Errorf("read base commit: %w", err)
		}
		tree = pc.TreeHash
	}
	newTree := tree
	for _, c := range changes {
		var blob *plumbing.Hash
		if !c.Deleted {
			h, err := writeBlob(repo, c.Content)
			if err != nil {
				return res, err
			}
			blob = &h
		}
		if newTree, err = editTree(repo, newTree, strings.Split(c.Path, "/"), blob); err != nil {
			return res, fmt.Errorf("build tree: %w", err)
		}
	}
	head := parent
	if newTree != tree || parent.IsZero() {
		if newTree.IsZero() {
			if newTree, err = writeTree(repo, nil); err != nil {
				return res, err
			}
		}
		var parents []plumbing.Hash
		if !parent.IsZero() {
			parents = []plumbing.Hash{parent}
		}
		if head, err = m.writeCommit(repo, newTree, parents, msg); err != nil {
			return res, fmt.Errorf("write commit: %w", err)
		}
		if err := repo.Storer.SetReference(plumbing.NewHashReference(branchRef, head)); err != nil {
			return res, err
		}
		res.Changed = true
	}
	res.Commit = head.String()
	return res, nil
}

// editTree sets (blob != nil) or removes (blob == nil) the file at parts
// below the tree base and returns the new root. Directories left empty by a
// removal are dropped; an empty root is returned as the zero hash. A file
// keeps its mode (an executable stays executable). Writing over a
// directory, symlink or submodule, or beneath a file, is refused.
func editTree(repo *git.Repository, base plumbing.Hash, parts []string, blob *plumbing.Hash) (plumbing.Hash, error) {
	var entries []object.TreeEntry
	var existing *object.TreeEntry
	if !base.IsZero() {
		t, err := repo.TreeObject(base)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		for i, e := range t.Entries {
			if e.Name == parts[0] {
				existing = &t.Entries[i]
				continue
			}
			entries = append(entries, e)
		}
	}
	if blob == nil && existing == nil {
		return base, nil // nothing to delete
	}
	if len(parts) == 1 {
		if blob != nil {
			mode := filemode.Regular
			if existing != nil {
				if err := writableMode(existing.Mode, parts[0]); err != nil {
					return plumbing.ZeroHash, err
				}
				mode = existing.Mode
			}
			entries = append(entries, object.TreeEntry{Name: parts[0], Mode: mode, Hash: *blob})
		}
	} else {
		var sub plumbing.Hash
		if existing != nil {
			if existing.Mode != filemode.Dir {
				if blob == nil {
					return base, nil // deleting below a file: nothing there
				}
				return plumbing.ZeroHash, fmt.Errorf("%s is a file, not a directory", parts[0])
			}
			sub = existing.Hash
		}
		h, err := editTree(repo, sub, parts[1:], blob)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		if !h.IsZero() {
			entries = append(entries, object.TreeEntry{Name: parts[0], Mode: filemode.Dir, Hash: h})
		}
	}
	if len(entries) == 0 {
		return plumbing.ZeroHash, nil
	}
	return writeTree(repo, entries)
}

// writableMode refuses to replace anything but a regular or executable file.
func writableMode(m filemode.FileMode, name string) error {
	switch m {
	case filemode.Regular, filemode.Executable, filemode.Deprecated:
		return nil
	case filemode.Dir:
		return fmt.Errorf("%s is a directory", name)
	case filemode.Symlink:
		return fmt.Errorf("%s is a symbolic link", name)
	case filemode.Submodule:
		return fmt.Errorf("%s is a submodule", name)
	}
	return fmt.Errorf("%s cannot be written", name)
}

// CheckWritable reports whether a file can be written at name in commit:
// name must not be a directory, symlink or submodule, and no parent may be
// a file.
func (m *Manager) CheckWritable(projectID int64, commit, name string) error {
	defer m.lock(projectID)()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return err
	}
	tree, err := treeAt(repo, commit)
	if err != nil || tree == nil {
		return err
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		e, err := tree.FindEntry(strings.Join(parts[:i+1], "/"))
		if err != nil {
			return nil // does not exist yet: fine
		}
		if i < len(parts)-1 {
			if e.Mode != filemode.Dir {
				return fmt.Errorf("%s is a file, not a directory", strings.Join(parts[:i+1], "/"))
			}
			continue
		}
		return writableMode(e.Mode, name)
	}
	return nil
}
