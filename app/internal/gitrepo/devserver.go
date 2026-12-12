package gitrepo

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Dev server support (issue #71): a project's files are served straight
// from git objects at a chosen commit, so switching commits is instant (no
// checkout, no build). These reads never fetch and never take the project
// lock: objects addressed by hash are immutable, and a slow fetch or run
// must not stall the pages, nor the pages a run.

// ErrCommitNotFound is returned when no commit matches an ID.
var ErrCommitNotFound = errors.New("no commit with that ID")

// ErrAmbiguousCommit is returned when an abbreviated ID matches several commits.
var ErrAmbiguousCommit = errors.New("the commit ID is ambiguous; give more characters")

// ErrNotCommitID is returned for input that is not a hexadecimal commit ID.
var ErrNotCommitID = errors.New("a commit ID is 4 to 40 hexadecimal characters")

var hexID = regexp.MustCompile(`^[0-9a-f]{4,40}$`)

// DevCommit is one commit listed for the dev server.
type DevCommit struct {
	Hash    string
	Subject string
	When    time.Time
	Refs    []string // branches whose tip it is, e.g. "main", "origin/main", "agentflow/run-3"
}

// Short returns the abbreviated hash.
func (c DevCommit) Short() string { return c.Hash[:min(len(c.Hash), 10)] }

func openNoLock(m *Manager, projectID int64) (*git.Repository, error) {
	repo, err := git.PlainOpen(m.Path(projectID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return nil, ErrCommitNotFound
	}
	return repo, err
}

// FindCommit returns the full hash of the commit that id (a full or
// abbreviated hexadecimal hash) names in the project's repository.
func (m *Manager) FindCommit(projectID int64, id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !hexID.MatchString(id) {
		return "", ErrNotCommitID
	}
	repo, err := openNoLock(m, projectID)
	if err != nil {
		return "", err
	}
	if len(id) == 40 {
		if _, err := repo.CommitObject(plumbing.NewHash(id)); err != nil {
			return "", ErrCommitNotFound
		}
		return id, nil
	}
	iter, err := repo.CommitObjects()
	if err != nil {
		return "", err
	}
	defer iter.Close()
	found := ""
	err = iter.ForEach(func(c *object.Commit) error {
		h := c.Hash.String()
		if !strings.HasPrefix(h, id) || h == found {
			return nil
		}
		if found != "" {
			return ErrAmbiguousCommit
		}
		found = h
		return nil
	})
	if err != nil {
		return "", err
	}
	if found == "" {
		return "", ErrCommitNotFound
	}
	return found, nil
}

// DevTip returns the commit the dev server follows when no commit is
// pinned: the local default branch (it holds merges), else origin's. ""
// means the repository has no such branch yet.
func (m *Manager) DevTip(p Project) (string, error) {
	site, err := m.OpenSite(p.ID)
	if err != nil {
		return "", err
	}
	return site.Tip(p.DefaultBranch), nil
}

// Site is a project repository opened once to serve dev server files, so
// one request resolves the commit and reads the file from the same
// *git.Repository instead of opening it twice (issue #84).
type Site struct {
	repo *git.Repository // nil when the project has no repository yet
}

// OpenSite opens a project's repository for dev server reads. A missing
// repository is not an error: Tip returns "" and Read SiteMissing.
func (m *Manager) OpenSite(projectID int64) (*Site, error) {
	repo, err := openNoLock(m, projectID)
	if errors.Is(err, ErrCommitNotFound) {
		return &Site{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &Site{repo: repo}, nil
}

// Tip is DevTip on the opened repository.
func (s *Site) Tip(defaultBranch string) string {
	if s.repo == nil {
		return ""
	}
	for _, name := range []plumbing.ReferenceName{
		plumbing.NewBranchReferenceName(defaultBranch),
		plumbing.NewRemoteReferenceName(remoteName, defaultBranch),
	} {
		if ref, err := s.repo.Reference(name, true); err == nil {
			return ref.Hash().String()
		}
	}
	return ""
}

// maxDevWalk bounds the history RecentCommits reads.
const maxDevWalk = 5000

// RecentCommits returns up to n commits reachable from the default branch
// (local and origin) and the Copperforge branches, newest first.
func (m *Manager) RecentCommits(p Project, n int) ([]DevCommit, error) {
	repo, err := openNoLock(m, p.ID)
	if errors.Is(err, ErrCommitNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	refs, err := repo.References()
	if err != nil {
		return nil, err
	}
	labels := map[plumbing.Hash][]string{}
	local := plumbing.NewBranchReferenceName(p.DefaultBranch)
	origin := plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch)
	_ = refs.ForEach(func(r *plumbing.Reference) error {
		name := r.Name()
		if r.Type() == plumbing.HashReference &&
			(name == local || name == origin || strings.HasPrefix(name.String(), BranchRefPrefix)) {
			labels[r.Hash()] = append(labels[r.Hash()], name.Short())
		}
		return nil
	})
	// Collect the commits reachable from the tips (bounded), count each
	// one's children, then emit newest first, never a commit before its
	// children (git log --date-order): timestamps have one-second
	// resolution, so time alone cannot order quick successive commits.
	commits := map[plumbing.Hash]*object.Commit{}
	children := map[plumbing.Hash]int{}
	var queue []plumbing.Hash
	for h := range labels {
		queue = append(queue, h)
	}
	for len(queue) > 0 && len(commits) < maxDevWalk {
		h := queue[0]
		queue = queue[1:]
		if commits[h] != nil {
			continue
		}
		c, err := repo.CommitObject(h)
		if err != nil {
			continue
		}
		commits[h] = c
		for _, ph := range c.ParentHashes {
			children[ph]++
			queue = append(queue, ph)
		}
	}
	var ready []*object.Commit
	for h, c := range commits {
		if children[h] == 0 {
			ready = append(ready, c)
		}
	}
	var out []DevCommit
	for len(out) < n && len(ready) > 0 {
		best := 0
		for i, c := range ready {
			if c.Committer.When.After(ready[best].Committer.When) ||
				(c.Committer.When.Equal(ready[best].Committer.When) && c.Hash.String() > ready[best].Hash.String()) {
				best = i
			}
		}
		c := ready[best]
		ready = append(ready[:best], ready[best+1:]...)
		names := labels[c.Hash]
		sort.Strings(names)
		out = append(out, DevCommit{Hash: c.Hash.String(), Subject: firstLine(c.Message), When: c.Committer.When, Refs: names})
		for _, ph := range c.ParentHashes {
			if children[ph]--; children[ph] == 0 && commits[ph] != nil {
				ready = append(ready, commits[ph])
			}
		}
	}
	return out, nil
}

// CommitInfo returns the subject and time of a commit.
func (m *Manager) CommitInfo(projectID int64, hash string) (DevCommit, error) {
	repo, err := openNoLock(m, projectID)
	if err != nil {
		return DevCommit{}, err
	}
	c, err := repo.CommitObject(plumbing.NewHash(hash))
	if err != nil {
		return DevCommit{}, ErrCommitNotFound
	}
	return DevCommit{Hash: c.Hash.String(), Subject: firstLine(c.Message), When: c.Committer.When}, nil
}

// MaxSiteFile bounds one file served by the dev server.
const MaxSiteFile = 8 << 20

// SiteEntry tells what a path is at a commit.
type SiteEntry int

// Results of SiteFile.
const (
	SiteMissing SiteEntry = iota
	SiteFile
	SiteDir
)

// ReadSite returns the file name at commit for the dev server. A directory
// is reported as SiteDir with no content, so the caller can redirect to
// its index; a missing commit or path is SiteMissing.
func (m *Manager) ReadSite(projectID int64, commit, name string) (SiteEntry, []byte, error) {
	site, err := m.OpenSite(projectID)
	if err != nil {
		return SiteMissing, nil, err
	}
	return site.Read(commit, name)
}

// Read is ReadSite on the opened repository.
func (s *Site) Read(commit, name string) (SiteEntry, []byte, error) {
	if s.repo == nil {
		return SiteMissing, nil, nil
	}
	c, err := s.repo.CommitObject(plumbing.NewHash(commit))
	if err != nil {
		return SiteMissing, nil, nil // a pinned commit that has vanished
	}
	tree, err := c.Tree()
	if err != nil {
		return SiteMissing, nil, err
	}
	entry, err := tree.FindEntry(name)
	if err != nil {
		return SiteMissing, nil, nil
	}
	if entry.Mode.IsFile() {
		f, err := tree.File(name)
		if err != nil {
			return SiteMissing, nil, nil
		}
		if f.Size > MaxSiteFile {
			return SiteMissing, nil, fmt.Errorf("file is too large (%d bytes, limit %d)", f.Size, MaxSiteFile)
		}
		r, err := f.Reader()
		if err != nil {
			return SiteMissing, nil, err
		}
		defer r.Close()
		b, err := io.ReadAll(r)
		return SiteFile, b, err
	}
	if _, err := tree.Tree(name); err == nil {
		return SiteDir, nil, nil
	}
	return SiteMissing, nil, nil
}
