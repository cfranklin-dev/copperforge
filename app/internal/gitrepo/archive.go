package gitrepo

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Downloads of a project's repository as a zip file (issue #33).

// MaxArchiveBytes caps the uncompressed size of the files in a download. The
// zip is built in memory so the repository lock is never held while a
// client reads it.
const MaxArchiveBytes = 512 << 20

// ErrNothingToDownload is returned when the requested branch has no commit.
var ErrNothingToDownload = errors.New("there is nothing to download yet")

// ErrBusy is returned when another operation holds the repository.
var ErrBusy = errors.New("the repository is busy; try again in a moment")

// ErrArchiveTooLarge is returned when the files exceed MaxArchiveBytes.
var ErrArchiveTooLarge = fmt.Errorf("the repository is larger than the download limit (%d MiB)", MaxArchiveBytes>>20)

// Archive is a zip of the files at one commit.
type Archive struct {
	Ref    string // branch the files come from, e.g. "origin/main" or "agentflow/run-7"
	Commit string
	Data   []byte
}

// Archive zips the files at the tip of branch, or at the project's base (the
// commit new run branches start from, see remoteBase; the local default
// branch without a remote) when branch is "". It never touches the network and never creates
// the repository. Every path in the zip sits below prefix + "/".
func (m *Manager) Archive(ctx context.Context, p Project, branch, prefix string) (Archive, error) {
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		return Archive{}, ErrBusy
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return Archive{}, ErrNothingToDownload
	}
	if err != nil {
		return Archive{}, err
	}
	var name plumbing.ReferenceName
	var hash plumbing.Hash
	switch {
	case branch != "":
		if err := validBranch(branch); err != nil {
			return Archive{}, err
		}
		name = plumbing.NewBranchReferenceName(branch)
	case p.Remote.URL != "":
		if name, hash, err = remoteBase(repo, p); err != nil {
			return Archive{}, err
		}
		if hash.IsZero() {
			return Archive{}, ErrNothingToDownload
		}
	default:
		name = plumbing.NewBranchReferenceName(p.DefaultBranch)
	}
	if hash.IsZero() {
		ref, err := repo.Reference(name, true)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			return Archive{}, ErrNothingToDownload
		}
		if err != nil {
			return Archive{}, err
		}
		hash = ref.Hash()
	}
	commit, err := repo.CommitObject(hash)
	if err != nil {
		return Archive{}, fmt.Errorf("read commit: %w", err)
	}
	tree, err := commit.Tree()
	if err != nil {
		return Archive{}, fmt.Errorf("read tree: %w", err)
	}
	data, err := zipTree(ctx, repo, tree, prefix, commit)
	if err != nil {
		return Archive{}, err
	}
	return Archive{Ref: name.Short(), Commit: commit.Hash.String(), Data: data}, nil
}

// ArchiveName is the safe base name (no extension) for a download of ref in
// a project, e.g. "my-shop-agentflow-run-7"; it is also the zip's top
// directory.
func ArchiveName(project, ref string) string {
	return slugOr(project, "project") + "-" + slugOr(strings.TrimPrefix(ref, remoteName+"/"), "files")
}

func zipTree(ctx context.Context, repo *git.Repository, tree *object.Tree, prefix string, c *object.Commit) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.SetComment(c.Hash.String())
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	var total int64
	files := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		var mode fs.FileMode
		switch entry.Mode {
		case filemode.Regular, filemode.Deprecated:
			mode = 0o644
		case filemode.Executable:
			mode = 0o755
		case filemode.Symlink:
			mode = fs.ModeSymlink | 0o777
		default:
			continue // directories (walked into) and submodules (no content here)
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if total += blob.Size; total > MaxArchiveBytes {
			return nil, ErrArchiveTooLarge
		}
		hdr := &zip.FileHeader{Name: strings.Trim(prefix, "/") + "/" + name, Method: zip.Deflate, Modified: c.Committer.When}
		if mode&fs.ModeSymlink != 0 {
			hdr.Method = zip.Store
		}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return nil, err
		}
		r, err := blob.Reader()
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(w, r)
		r.Close()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		files++
	}
	if files == 0 {
		return nil, ErrNothingToDownload
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
