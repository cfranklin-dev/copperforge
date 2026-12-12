package gitrepo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Dev and prod branches (issue #111). A project's default branch is its dev
// branch: runs start from it and merges land on it. Its prod branch (named
// in the deployment settings, "prod" by default) is created in Copperforge's
// copy of the repository on the first promotion and moves by Promote, which
// merges dev into it after a person confirmed, by files a person uploads to
// it (CommitProd, issue #172) and by automatic sync's Pull. Promoting or
// uploading is what deploys, when deployments are on.

// ErrNothingToPromote is returned when prod already has every dev commit.
var ErrNothingToPromote = errors.New("prod already has every commit of the dev branch")

// ErrNoDevCommit is returned when the dev branch has no commit yet.
var ErrNoDevCommit = errors.New("the dev branch has no commits yet")

var prodBranchName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,99}$`)

// ValidProdBranch checks a prod branch name: a plain branch name that is
// not the dev branch and not one of Copperforge's own agentflow/ branches.
func ValidProdBranch(name, dev string) error {
	switch {
	case !prodBranchName.MatchString(name), strings.Contains(name, ".."), strings.Contains(name, "//"),
		strings.HasSuffix(name, "/"), strings.HasSuffix(name, "."), strings.HasSuffix(name, ".lock"):
		return fmt.Errorf("%q is not a valid branch name", name)
	case strings.HasPrefix("refs/heads/"+name+"/", BranchRefPrefix) || strings.HasPrefix("refs/heads/"+name, BranchRefPrefix):
		return errors.New("the prod branch cannot be an agentflow/ branch")
	case name == dev:
		return errors.New("the prod branch must differ from the dev (default) branch")
	}
	return nil
}

// PromoteResult reports what Promote did.
type PromoteResult struct {
	Branch      string // the prod branch
	Commit      string // its new tip
	Previous    string // its tip before ("" when it was created)
	FastForward bool
	Created     bool
	Pushed      bool
	Commits     int    // dev commits that reached prod
	Warning     string // a failed fetch or push; prod still moved locally
	HostKey     string
}

// Promote merges the project's dev (default) branch into its prod branch:
// it creates prod at the dev tip the first time, fast-forwards when it can
// and otherwise writes a merge commit (a conflict writes nothing). With a
// remote it fetches both branches first, so prod also takes commits pushed
// to the remote's prod, and when pushProd is set (only for a person's confirmed
// request on a project that allows pushing) it pushes prod afterwards,
// never forced. A failed push is a warning: prod moved locally either way.
func (m *Manager) Promote(ctx context.Context, p Project, prod string, pushProd bool) (PromoteResult, error) {
	res := PromoteResult{Branch: prod}
	if err := ValidProdBranch(prod, p.DefaultBranch); err != nil {
		return res, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	res.Warning, _ = fetch(ctx, repo, p, a)
	pp := p
	pp.DefaultBranch = prod
	if p.Remote.URL != "" {
		_, _ = fetch(ctx, repo, pp, a) // a remote without prod is fine
	}

	dev, err := m.targetTip(repo, p)
	if err != nil {
		return res, fmt.Errorf("prepare %s: %w", p.DefaultBranch, err)
	}
	if dev.IsZero() {
		return res, ErrNoDevCommit
	}
	var before plumbing.Hash
	if p.Remote.URL != "" {
		before, err = m.targetTip(repo, pp) // local prod, synced with origin/prod
	} else {
		before, err = m.localTip(repo, pp)
	}
	if err != nil {
		return res, fmt.Errorf("prepare %s: %w", prod, err)
	}
	head := dev
	switch {
	case before.IsZero():
		res.Created, res.FastForward = true, true
	default:
		res.Previous = before.String()
		if done, err := isAncestor(repo, dev, before); err != nil {
			return res, err
		} else if done {
			res.Commit = before.String()
			return res, ErrNothingToPromote
		}
		ff, err := isAncestor(repo, before, dev)
		if err != nil {
			return res, err
		}
		if ff {
			res.FastForward = true
		} else if head, err = m.mergeCommits(repo, before, dev, fmt.Sprintf("Promote %s to %s", p.DefaultBranch, prod)); err != nil {
			return res, err
		}
	}
	if !res.Created { // a new prod is the dev tip, which merges already checked
		if marked, err := markerPaths(repo, before, head); err != nil {
			return res, err
		} else if len(marked) > 0 {
			return res, &MarkerError{Paths: marked}
		}
	}
	if n, err := countOnly(repo, dev, before); err == nil {
		res.Commits = n
	}
	ref := plumbing.NewBranchReferenceName(prod)
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, head)); err != nil {
		return res, err
	}
	res.Commit = head.String()
	if pushProd && p.AllowPush && p.Remote.URL != "" {
		if w := push(ctx, repo, p.Remote.URL, ref, a); w != "" {
			res.Warning = strings.TrimSpace(res.Warning + "\n" + w)
		} else {
			res.Pushed = true
			_ = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName(remoteName, prod), head))
		}
	}
	return res, nil
}

// ProdStatus compares a project's dev and prod branches for display.
type ProdStatus struct {
	Dev, Prod   string // branch names
	DevTip      string // local dev tip, else origin's ("" = none)
	ProdTip     string // local prod tip ("" = not created yet)
	Ahead       int    // dev commits prod lacks
	DevSubject  string
	ProdSubject string
}

// ProdStatus reads both branches without touching the network and without
// waiting for the repository lock (ErrBusy).
func (m *Manager) ProdStatus(p Project, prod string) (ProdStatus, error) {
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		return ProdStatus{Dev: p.DefaultBranch, Prod: prod}, ErrBusy
	}
	defer unlock()
	return m.prodStatus(p, prod)
}

// ProdStatusWait is ProdStatus waiting for the repository lock, for
// background work that must not give up because a page or another
// operation briefly holds it (a deployment after a merge or pull).
func (m *Manager) ProdStatusWait(p Project, prod string) (ProdStatus, error) {
	defer m.lock(p.ID)()
	return m.prodStatus(p, prod)
}

// prodStatus is ProdStatus's work; the caller holds the lock.
func (m *Manager) prodStatus(p Project, prod string) (ProdStatus, error) {
	st := ProdStatus{Dev: p.DefaultBranch, Prod: prod}
	repo, err := git.PlainOpen(m.Path(p.ID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	tip := func(names ...plumbing.ReferenceName) (plumbing.Hash, string) {
		for _, n := range names {
			if ref, err := repo.Reference(n, true); err == nil {
				if c, err := repo.CommitObject(ref.Hash()); err == nil {
					return ref.Hash(), firstLine(c.Message)
				}
			}
		}
		return plumbing.ZeroHash, ""
	}
	dev, ds := tip(plumbing.NewBranchReferenceName(p.DefaultBranch), plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch))
	prd, ps := tip(plumbing.NewBranchReferenceName(prod), plumbing.NewRemoteReferenceName(remoteName, prod))
	if !dev.IsZero() {
		st.DevTip, st.DevSubject = dev.String(), ds
	}
	if !prd.IsZero() {
		st.ProdTip, st.ProdSubject = prd.String(), ps
	}
	if !dev.IsZero() {
		if st.Ahead, err = countOnly(repo, dev, prd); err != nil {
			return st, err
		}
	}
	return st, nil
}

// commitAt opens the repository and resolves a full commit ID. Objects
// addressed by hash never change, so no lock is taken.
func (m *Manager) commitAt(projectID int64, commit string) (*git.Repository, *object.Commit, error) {
	if !fullHash.MatchString(commit) {
		return nil, nil, fmt.Errorf("invalid commit ID %q", commit)
	}
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return nil, nil, fmt.Errorf("open repository: %w", err)
	}
	c, err := repo.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return nil, nil, fmt.Errorf("commit %s: %w", commit, err)
	}
	return repo, c, nil
}

// Tarball returns a gzipped tar of the files at commit, without
// Copperforge's run records (.agentflow/), for upload to a deployment
// target. Paths are relative ("./" free); modes and symlinks are kept.
func (m *Manager) Tarball(ctx context.Context, projectID int64, commit string) ([]byte, error) {
	repo, c, err := m.commitAt(projectID, commit)
	if err != nil {
		return nil, err
	}
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	var total int64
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
		if strings.HasPrefix(name+"/", RecordsDir) {
			continue
		}
		hdr := &tar.Header{Name: name, ModTime: c.Committer.When, Format: tar.FormatPAX}
		switch entry.Mode {
		case filemode.Regular, filemode.Deprecated:
			hdr.Typeflag, hdr.Mode = tar.TypeReg, 0o644
		case filemode.Executable:
			hdr.Typeflag, hdr.Mode = tar.TypeReg, 0o755
		case filemode.Symlink:
			hdr.Typeflag, hdr.Mode = tar.TypeSymlink, 0o777
		default:
			continue // directories (walked into) and submodules
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if total += blob.Size; total > MaxArchiveBytes {
			return nil, ErrArchiveTooLarge
		}
		data, err := blobBytes(blob)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		if hdr.Typeflag == tar.TypeSymlink {
			hdr.Linkname = string(data)
		} else {
			hdr.Size = int64(len(data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, err
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write(data); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func blobBytes(b *object.Blob) ([]byte, error) {
	r, err := b.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// TreeFile is one file of a commit, read for a security review.
type TreeFile struct {
	Path    string
	Size    int64
	Content string // "" when Skipped
	Skipped string // why the content was left out ("binary", "too large", "over the total limit")
}

// TreeFiles is a commit's files for a security review.
type TreeFiles struct {
	Commit string
	Files  []TreeFile
	Total  int // content bytes included
}

// ReadTree lists the files at commit (without .agentflow/) and reads the
// UTF-8 text ones up to maxFile bytes each and maxTotal bytes in all; the
// rest are listed with the reason they were skipped.
func (m *Manager) ReadTree(ctx context.Context, projectID int64, commit string, maxFile, maxTotal int) (TreeFiles, error) {
	out := TreeFiles{Commit: commit}
	repo, c, err := m.commitAt(projectID, commit)
	if err != nil {
		return out, err
	}
	tree, err := c.Tree()
	if err != nil {
		return out, err
	}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, err
		}
		if strings.HasPrefix(name+"/", RecordsDir) || !entry.Mode.IsFile() {
			continue
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return out, fmt.Errorf("read %s: %w", name, err)
		}
		f := TreeFile{Path: name, Size: blob.Size}
		switch {
		case entry.Mode == filemode.Symlink:
			f.Skipped = "symlink"
		case blob.Size > int64(maxFile):
			f.Skipped = "too large"
		case out.Total+int(blob.Size) > maxTotal:
			f.Skipped = "over the total limit"
		default:
			data, err := blobBytes(blob)
			if err != nil {
				return out, fmt.Errorf("read %s: %w", name, err)
			}
			if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
				f.Skipped = "binary"
				break
			}
			f.Content = string(data)
			out.Total += len(data)
		}
		out.Files = append(out.Files, f)
	}
	return out, nil
}

// HasBranch reports whether Copperforge's copy of the repository has the
// local branch (no lock, no network; false when anything fails).
func (m *Manager) HasBranch(projectID int64, branch string) bool {
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return false
	}
	_, err = repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	return err == nil
}
