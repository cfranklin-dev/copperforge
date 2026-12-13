package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

// Branch merging (issue #35). Copperforge branches (agentflow/*) are merged
// into the project's local default branch, refs/heads/<default>. For a
// project without a remote that branch is also where run branches start, so
// a merge is visible to the next run at once. For a project with a remote,
// run branches start from the local default branch while it is ahead of or
// diverged from origin/<default> (remoteBase, issue #191), so a merge
// reaches later runs at once too; nothing here ever pushes (PushDefault
// does, when a person asks).
//
// go-git only fast-forwards, so a real merge is done on trees: a path changed
// on one side only takes that side's version, and a path changed on both
// sides in different ways is a conflict. There are no line-level merges and
// no conflict markers: a conflicting merge is refused and changes nothing.

// RecordsDir holds Copperforge's own run records inside a repository.
const RecordsDir = ".agentflow/"

// ErrAlreadyMerged is returned when the branch is already contained in the
// default branch.
var ErrAlreadyMerged = errors.New("the branch is already merged")

// ErrBranchNotFound is returned for a branch that does not exist.
var ErrBranchNotFound = errors.New("branch not found")

// ConflictError lists the paths changed differently on both sides.
type ConflictError struct{ Paths []string }

func (e *ConflictError) Error() string {
	const show = 10
	p := e.Paths
	more := ""
	if len(p) > show {
		more = fmt.Sprintf(" and %d more", len(p)-show)
		p = p[:show]
	}
	return "merge conflict in " + strings.Join(p, ", ") + more + "; nothing was merged"
}

// BranchInfo describes one unmerged Copperforge branch.
type BranchInfo struct {
	Name    string // e.g. agentflow/run-42
	Commit  string
	Subject string // first line of the tip's message
	When    time.Time
	Ahead   int   // commits on the branch that the default branch lacks
	RunID   int64 // > 0 for run branches
	// Files counts changed paths outside .agentflow/ since the merge base;
	// RecordsOnly is set when the branch changes nothing else.
	Files       int
	RecordsOnly bool
}

// BranchList is the Branches tab's view of a repository.
type BranchList struct {
	Exists   bool
	Busy     bool   // another operation holds the repository; nothing else is set
	Target   string // the branch merges go into, e.g. main
	Commit   string // its tip ("" when it has no commit yet)
	Unmerged []BranchInfo
	// Recent is the target's first-parent history, newest first, for
	// reverting (issue #100).
	Recent []RecentCommit
	// For projects with a remote: how the local default branch relates to
	// origin/<default> as last fetched.
	Remote   bool
	Unpushed int  // local commits origin lacks
	Behind   int  // origin commits the local branch lacks
	Diverged bool // both of the above
}

// MergeResult reports what MergeBranch or PushDefault did.
type MergeResult struct {
	Target      string
	Commit      string
	FastForward bool
	Changed     bool // the default branch moved
	Pushed      bool
	Warning     string
	HostKey     string
}

// targetTip returns the commit merges build on: the local default branch,
// fast-forwarded to origin/<default> when it is missing or behind. When the
// two have diverged, origin's commits are merged in first, so a later push
// is a fast-forward. A local branch with no history in common with origin
// (left from before the project had this remote) is reset to origin, so old
// history never reaches the remote. It returns the zero hash for an empty
// repository.
func (m *Manager) targetTip(repo *git.Repository, p Project) (plumbing.Hash, error) {
	local := plumbing.NewBranchReferenceName(p.DefaultBranch)
	if p.Remote.URL == "" {
		_, h, err := m.base(repo, p) // creates the README commit on first use
		return h, err
	}
	var lh, oh plumbing.Hash
	if ref, err := repo.Reference(local, true); err == nil {
		lh = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, err
	}
	if ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true); err == nil {
		oh = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, err
	}
	switch {
	case oh.IsZero():
		return lh, nil
	case lh.IsZero():
		return oh, repo.Storer.SetReference(plumbing.NewHashReference(local, oh))
	}
	contained, err := isAncestor(repo, oh, lh)
	if err != nil || contained {
		return lh, err
	}
	behind, err := isAncestor(repo, lh, oh)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	related, err := haveCommonHistory(repo, lh, oh)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if behind || !related {
		return oh, repo.Storer.SetReference(plumbing.NewHashReference(local, oh))
	}
	h, err := m.mergeCommits(repo, lh, oh, fmt.Sprintf("Merge %s/%s into %s", remoteName, p.DefaultBranch, p.DefaultBranch))
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return h, repo.Storer.SetReference(plumbing.NewHashReference(local, h))
}

// isAncestor reports whether a is reachable from b (a == b counts).
func isAncestor(repo *git.Repository, a, b plumbing.Hash) (bool, error) {
	if a == b {
		return true, nil
	}
	ca, err := repo.CommitObject(a)
	if err != nil {
		return false, err
	}
	cb, err := repo.CommitObject(b)
	if err != nil {
		return false, err
	}
	return ca.IsAncestor(cb)
}

// haveCommonHistory reports whether two commits share an ancestor.
func haveCommonHistory(repo *git.Repository, a, b plumbing.Hash) (bool, error) {
	ca, err := repo.CommitObject(a)
	if err != nil {
		return false, err
	}
	cb, err := repo.CommitObject(b)
	if err != nil {
		return false, err
	}
	bases, err := ca.MergeBase(cb)
	return len(bases) > 0, err
}

// ErrUnrelated is returned when merging histories with no common commit.
var ErrUnrelated = errors.New("the branch has no history in common with the default branch; nothing was merged")

// mergeCommits writes a merge commit of theirs into ours and returns it.
// ours must not already contain theirs, and theirs must not contain ours
// (callers fast-forward that case).
func (m *Manager) mergeCommits(repo *git.Repository, ours, theirs plumbing.Hash, msg string) (plumbing.Hash, error) {
	co, err := repo.CommitObject(ours)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	ct, err := repo.CommitObject(theirs)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	bases, err := co.MergeBase(ct)
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("find merge base: %w", err)
	}
	if len(bases) == 0 {
		return plumbing.ZeroHash, ErrUnrelated
	}
	baseTree, err := bases[0].Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	tree, err := m.mergeTrees(repo, baseTree, co, ct)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return m.writeCommit(repo, tree, []plumbing.Hash{ours, theirs}, msg)
}

// entryChange is the state of one path on one side after a change.
type entryChange struct {
	deleted bool
	entry   object.TreeEntry
}

func changesSince(base, tip *object.Tree) (map[string]entryChange, error) {
	diff, err := object.DiffTree(base, tip)
	if err != nil {
		return nil, err
	}
	out := make(map[string]entryChange, len(diff))
	for _, c := range diff {
		action, err := c.Action()
		if err != nil {
			return nil, err
		}
		switch action {
		case merkletrie.Insert, merkletrie.Modify:
			out[c.To.Name] = entryChange{entry: c.To.TreeEntry}
		case merkletrie.Delete:
			out[c.From.Name] = entryChange{deleted: true}
		}
	}
	return out, nil
}

func sameChange(a, b entryChange) bool {
	if a.deleted || b.deleted {
		return a.deleted == b.deleted
	}
	return a.entry.Hash == b.entry.Hash && a.entry.Mode == b.entry.Mode
}

// mergeTrees applies theirs' changes since base onto ours' tree.
func (m *Manager) mergeTrees(repo *git.Repository, base *object.Tree, ours, theirs *object.Commit) (plumbing.Hash, error) {
	ot, err := ours.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	tt, err := theirs.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	oc, err := changesSince(base, ot)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	tc, err := changesSince(base, tt)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	var conflicts, deletes, writes []string
	for p, c := range tc {
		if o, ok := oc[p]; ok && !sameChange(o, c) {
			conflicts = append(conflicts, p)
			continue
		} else if ok {
			continue // both sides made the same change
		}
		if c.deleted {
			deletes = append(deletes, p)
		} else {
			writes = append(writes, p)
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return plumbing.ZeroHash, &ConflictError{Paths: conflicts}
	}
	sort.Strings(deletes)
	sort.Strings(writes)
	tree := ours.TreeHash
	for _, p := range deletes {
		if tree, err = putEntry(repo, tree, strings.Split(p, "/"), nil); err != nil {
			return plumbing.ZeroHash, &ConflictError{Paths: []string{p}}
		}
	}
	for _, p := range writes {
		e := tc[p].entry
		if tree, err = putEntry(repo, tree, strings.Split(p, "/"), &e); err != nil {
			return plumbing.ZeroHash, &ConflictError{Paths: []string{p}}
		}
	}
	if tree.IsZero() {
		return writeTree(repo, nil)
	}
	return tree, nil
}

// putEntry sets (entry != nil, keeping its mode and hash) or removes the
// entry at parts below base and returns the new root (zero when empty). A
// file in the way of a directory, or a directory where a file goes, is an
// error.
func putEntry(repo *git.Repository, base plumbing.Hash, parts []string, entry *object.TreeEntry) (plumbing.Hash, error) {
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
	if len(parts) == 1 {
		if entry != nil {
			if existing != nil && existing.Mode == filemode.Dir {
				return plumbing.ZeroHash, fmt.Errorf("%s is a directory", parts[0])
			}
			entries = append(entries, object.TreeEntry{Name: parts[0], Mode: entry.Mode, Hash: entry.Hash})
		}
	} else {
		var sub plumbing.Hash
		if existing != nil {
			if existing.Mode != filemode.Dir {
				if entry == nil {
					entries = append(entries, *existing)
					return writeTree(repo, entries)
				}
				return plumbing.ZeroHash, fmt.Errorf("%s is a file", parts[0])
			}
			sub = existing.Hash
		}
		h, err := putEntry(repo, sub, parts[1:], entry)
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

// MergeBranch merges an Copperforge branch into the project's local default
// branch: a fast-forward when possible, else a merge commit with message
// msg. It fetches first (a failed fetch is only a warning) and never pushes.
func (m *Manager) MergeBranch(ctx context.Context, p Project, branch, msg string) (MergeResult, error) {
	res := MergeResult{Target: p.DefaultBranch}
	if err := validBranch(branch); err != nil {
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

	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return res, fmt.Errorf("%w: %s", ErrBranchNotFound, branch)
	}
	if err != nil {
		return res, err
	}
	theirs := ref.Hash()
	before, err := m.localTip(repo, p)
	if err != nil {
		return res, err
	}
	ours, err := m.targetTip(repo, p)
	if err != nil {
		return res, fmt.Errorf("prepare %s: %w", p.DefaultBranch, err)
	}
	local := plumbing.NewBranchReferenceName(p.DefaultBranch)
	head := theirs
	switch {
	case ours.IsZero():
		res.FastForward = true
	default:
		if done, err := isAncestor(repo, theirs, ours); err != nil {
			return res, err
		} else if done {
			res.Commit, res.Changed = ours.String(), ours != before
			return res, ErrAlreadyMerged
		}
		ff, err := isAncestor(repo, ours, theirs)
		if err != nil {
			return res, err
		}
		if ff {
			res.FastForward = true
		} else if head, err = m.mergeCommits(repo, ours, theirs, msg); err != nil {
			// Undo a fast-forward or origin merge targetTip made, so a
			// refused merge leaves the branch as it was.
			if !before.IsZero() && before != ours {
				_ = repo.Storer.SetReference(plumbing.NewHashReference(local, before))
			}
			return res, err
		}
	}
	// Issue #102: never merge files that still hold conflict markers (a
	// resolver run that left one unresolved).
	if marked, err := markerPaths(repo, ours, head); err != nil {
		return res, err
	} else if len(marked) > 0 {
		if !before.IsZero() && before != ours {
			_ = repo.Storer.SetReference(plumbing.NewHashReference(local, before))
		}
		return res, &MarkerError{Paths: marked}
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(local, head)); err != nil {
		return res, err
	}
	res.Commit, res.Changed = head.String(), true
	return res, nil
}

func (m *Manager) localTip(repo *git.Repository, p Project) (plumbing.Hash, error) {
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(p.DefaultBranch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

// ErrNothingToPush is returned when origin already has the default branch.
var ErrNothingToPush = errors.New("the remote already has every commit of the default branch")

// PushDefault pushes the local default branch to origin: for a person's
// explicit, confirmed request, or after a change on a project with
// automatic sync on (issue #141). It is never forced. When origin has moved on since the last merge, its commits are
// merged into the local branch first (a conflict stops the push).
func (m *Manager) PushDefault(ctx context.Context, p Project) (MergeResult, error) {
	res := MergeResult{Target: p.DefaultBranch}
	if !p.AllowPush {
		return res, ErrPushNotAllowed
	}
	if p.Remote.URL == "" {
		return res, ErrNoRemote
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	if w, reached := fetch(ctx, repo, p, a); !reached {
		return res, errors.New(w)
	}
	before, err := m.localTip(repo, p)
	if err != nil {
		return res, err
	}
	if before.IsZero() {
		return res, ErrNothingToPush
	}
	tip, err := m.targetTip(repo, p)
	if err != nil {
		return res, err
	}
	res.Commit, res.Changed = tip.String(), tip != before
	if ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true); err == nil && ref.Hash() == tip {
		return res, ErrNothingToPush
	}
	if w := push(ctx, repo, p.Remote.URL, plumbing.NewBranchReferenceName(p.DefaultBranch), a); w != "" {
		return res, errors.New(w)
	}
	// Record what origin now has, so the tab shows the branch in sync.
	_ = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), tip))
	res.Pushed = true
	return res, nil
}

// Branches lists the Copperforge branches that the default branch does not
// contain, newest first. It never touches the network and never waits for
// the repository lock.
func (m *Manager) Branches(p Project) (BranchList, error) {
	bl := BranchList{Target: p.DefaultBranch, Remote: p.Remote.URL != ""}
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		bl.Busy = true
		return bl, nil
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return bl, nil
	}
	if err != nil {
		return bl, err
	}
	bl.Exists = true
	local, err := m.localTip(repo, p)
	if err != nil {
		return bl, err
	}
	target := local
	if bl.Remote {
		var origin plumbing.Hash
		if ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true); err == nil {
			origin = ref.Hash()
		}
		switch {
		case local.IsZero():
			target = origin
		case !origin.IsZero() && origin != local:
			related, err := haveCommonHistory(repo, local, origin)
			if err != nil {
				return bl, err
			}
			if !related {
				target = origin // the next merge resets the stale local branch
				break
			}
			if bl.Unpushed, err = countOnly(repo, local, origin); err != nil {
				return bl, err
			}
			if bl.Behind, err = countOnly(repo, origin, local); err != nil {
				return bl, err
			}
			bl.Diverged = bl.Unpushed > 0 && bl.Behind > 0
			if bl.Unpushed == 0 {
				target = origin // a merge fast-forwards the local branch first
			}
		}
	}
	if !target.IsZero() {
		bl.Commit = target.String()
		if bl.Recent, err = recentCommits(repo, target, RecentLimit); err != nil {
			return bl, err
		}
	}
	refs, err := repo.References()
	if err != nil {
		return bl, err
	}
	var branches []*plumbing.Reference
	_ = refs.ForEach(func(r *plumbing.Reference) error {
		if r.Type() == plumbing.HashReference && strings.HasPrefix(r.Name().String(), BranchRefPrefix) {
			branches = append(branches, r)
		}
		return nil
	})
	inTarget, err := reachable(repo, target)
	if err != nil {
		return bl, err
	}
	var targetCommit *object.Commit
	if !target.IsZero() {
		if targetCommit, err = repo.CommitObject(target); err != nil {
			return bl, err
		}
	}
	for _, r := range branches {
		c, err := repo.CommitObject(r.Hash())
		if err != nil {
			continue
		}
		bi := BranchInfo{Name: r.Name().Short(), Commit: r.Hash().String(), Subject: firstLine(c.Message), When: c.Committer.When}
		if n, err := strconv.ParseInt(strings.TrimPrefix(bi.Name, "agentflow/run-"), 10, 64); err == nil && strings.HasPrefix(bi.Name, "agentflow/run-") {
			bi.RunID = n
		}
		var baseTree *object.Tree
		if targetCommit != nil {
			if r.Hash() == target {
				continue
			}
			if inTarget[r.Hash()] {
				continue
			}
			if bases, err := c.MergeBase(targetCommit); err == nil && len(bases) > 0 {
				baseTree, _ = bases[0].Tree()
			}
		}
		if bi.Ahead, err = countNew(repo, r.Hash(), inTarget); err != nil {
			return bl, err
		}
		if baseTree == nil {
			baseTree = &object.Tree{}
		}
		if tip, err := c.Tree(); err == nil {
			if ch, err := changesSince(baseTree, tip); err == nil {
				for path := range ch {
					if !strings.HasPrefix(path, RecordsDir) {
						bi.Files++
					}
				}
			}
		}
		bi.RecordsOnly = bi.Files == 0
		bl.Unmerged = append(bl.Unmerged, bi)
	}
	sort.Slice(bl.Unmerged, func(i, j int) bool {
		a, b := bl.Unmerged[i], bl.Unmerged[j]
		if !a.When.Equal(b.When) {
			return a.When.After(b.When)
		}
		return a.Name > b.Name
	})
	return bl, nil
}

// maxWalk bounds history walks for the branch list.
const maxWalk = 100000

// reachable returns the commits reachable from h (nil for the zero hash).
func reachable(repo *git.Repository, h plumbing.Hash) (map[plumbing.Hash]bool, error) {
	seen := map[plumbing.Hash]bool{}
	if h.IsZero() {
		return seen, nil
	}
	c, err := repo.CommitObject(h)
	if err != nil {
		return nil, err
	}
	err = object.NewCommitPreorderIter(c, nil, nil).ForEach(func(c *object.Commit) error {
		seen[c.Hash] = true
		if len(seen) >= maxWalk {
			return storer.ErrStop
		}
		return nil
	})
	return seen, err
}

// countNew counts the commits reachable from tip that are not in exclude.
func countNew(repo *git.Repository, tip plumbing.Hash, exclude map[plumbing.Hash]bool) (int, error) {
	c, err := repo.CommitObject(tip)
	if err != nil {
		return 0, err
	}
	n := 0
	err = object.NewCommitPreorderIter(c, exclude, nil).ForEach(func(c *object.Commit) error {
		if !exclude[c.Hash] {
			n++
		}
		if n >= maxWalk {
			return storer.ErrStop
		}
		return nil
	})
	return n, err
}

// countOnly counts the commits reachable from tip but not from other.
func countOnly(repo *git.Repository, tip, other plumbing.Hash) (int, error) {
	exclude, err := reachable(repo, other)
	if err != nil {
		return 0, err
	}
	return countNew(repo, tip, exclude)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}
