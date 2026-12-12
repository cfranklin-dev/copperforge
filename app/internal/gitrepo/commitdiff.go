package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

// Commit diffs (issue #107): the Branches tab's popup shows what one commit
// changed against its first parent (against nothing for the first commit;
// a merge commit shows everything it brought into its first parent). It
// reads only and never fetches. Like the dev server's reads it takes no
// project lock: objects addressed by hash are immutable, so a slow fetch or
// run never makes the popup wait or report busy.

// Limits for a commit diff. Files past MaxCommitDiffFiles, or once the
// diff holds MaxCommitDiffLines lines, are listed by name only.
const (
	MaxCommitDiffFiles = 200
	MaxCommitDiffLines = 6000
	maxCommitMessage   = 8000 // runes of the commit message kept
)

// CommitFile is one changed path of a commit.
type CommitFile struct {
	Path      string
	New       bool // added by the commit
	Deleted   bool // removed by the commit
	Adds      int
	Dels      int
	Lines     []DiffLine
	Truncated bool   // Lines was cut at MaxDiffLines
	Note      string // why there is no diff (binary, too large, limit reached)
}

// Records reports whether the file is one of Copperforge's run records
// (under RecordsDir).
func (f CommitFile) Records() bool { return strings.HasPrefix(f.Path, RecordsDir) }

// CommitDiff is a commit with its changes against its first parent.
type CommitDiff struct {
	Hash    string
	Subject string
	Message string // full message, capped
	Author  string
	When    time.Time
	Parents []string
	Files   []CommitFile
	// Omitted counts changed files past MaxCommitDiffFiles (not listed).
	Omitted int
	// Limited is set when the line budget ran out and later files have no
	// diff.
	Limited bool
}

// Root reports whether the commit has no parent (it is diffed against an
// empty tree).
func (c CommitDiff) Root() bool { return len(c.Parents) == 0 }

// Merge reports whether the commit has more than one parent.
func (c CommitDiff) Merge() bool { return len(c.Parents) > 1 }

// Adds totals the added lines of the listed files.
func (c CommitDiff) Adds() (n int) {
	for _, f := range c.Files {
		n += f.Adds
	}
	return n
}

// Dels totals the removed lines of the listed files.
func (c CommitDiff) Dels() (n int) {
	for _, f := range c.Files {
		n += f.Dels
	}
	return n
}

// CommitDiff returns commit (a full hash) with its diff against its first
// parent. It never fetches and takes no lock (see above).
func (m *Manager) CommitDiff(projectID int64, commit string) (CommitDiff, error) {
	var out CommitDiff
	commit = strings.ToLower(strings.TrimSpace(commit))
	if !fullHash.MatchString(commit) {
		return out, ErrNotCommitID
	}
	repo, err := git.PlainOpen(m.Path(projectID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return out, ErrCommitNotFound
	}
	if err != nil {
		return out, err
	}
	c, err := repo.CommitObject(plumbing.NewHash(commit))
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return out, ErrCommitNotFound
	}
	if err != nil {
		return out, err
	}
	msg := strings.TrimSpace(c.Message)
	if r := []rune(msg); len(r) > maxCommitMessage {
		msg = string(r[:maxCommitMessage]) + "…"
	}
	out = CommitDiff{Hash: c.Hash.String(), Subject: firstLine(c.Message), Message: msg, Author: c.Author.Name, When: c.Committer.When}
	for _, p := range c.ParentHashes {
		out.Parents = append(out.Parents, p.String())
	}
	tree, err := c.Tree()
	if err != nil {
		return out, err
	}
	var parent *object.Tree // nil = empty tree for the first commit
	if len(c.ParentHashes) > 0 {
		pc, err := repo.CommitObject(c.ParentHashes[0])
		if err != nil {
			return out, fmt.Errorf("read parent: %w", err)
		}
		if parent, err = pc.Tree(); err != nil {
			return out, err
		}
	}
	err = diffTrees(&out, parent, tree)
	return out, err
}

// BranchDiff returns the changes between two commits (full hashes) of the
// repository, as a CommitDiff without commit details: what merging to adds
// when from is still the target branch's tip (issue #178).
func (m *Manager) BranchDiff(projectID int64, from, to string) (CommitDiff, error) {
	var out CommitDiff
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return out, err
	}
	var trees [2]*object.Tree
	for i, h := range []string{from, to} {
		if !fullHash.MatchString(h) {
			return out, ErrNotCommitID
		}
		c, err := repo.CommitObject(plumbing.NewHash(h))
		if err != nil {
			return out, fmt.Errorf("read commit: %w", err)
		}
		if trees[i], err = c.Tree(); err != nil {
			return out, err
		}
	}
	err = diffTrees(&out, trees[0], trees[1])
	return out, err
}

// diffTrees fills out's files with the changes from parent (nil = empty)
// to tree, within the limits above.
func diffTrees(out *CommitDiff, parent, tree *object.Tree) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	changes, err := object.DiffTreeContext(ctx, parent, tree)
	if err != nil {
		return err
	}
	type change struct {
		path       string
		ins, del   bool
		from, to   object.ChangeEntry
		hasF, hasT bool
	}
	var list []change
	for _, ch := range changes {
		action, err := ch.Action()
		if err != nil {
			return err
		}
		x := change{from: ch.From, to: ch.To}
		switch action {
		case merkletrie.Insert:
			x.path, x.ins, x.hasT = ch.To.Name, true, true
		case merkletrie.Delete:
			x.path, x.del, x.hasF = ch.From.Name, true, true
		default:
			x.path, x.hasF, x.hasT = ch.To.Name, true, true
		}
		list = append(list, x)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].path < list[j].path })
	if len(list) > MaxCommitDiffFiles {
		out.Omitted = len(list) - MaxCommitDiffFiles
		list = list[:MaxCommitDiffFiles]
	}
	budget := MaxCommitDiffLines
	for _, x := range list {
		f := CommitFile{Path: x.path, New: x.ins, Deleted: x.del}
		if budget <= 0 {
			f.Note = "diff limit reached; not shown"
			out.Limited = true
			out.Files = append(out.Files, f)
			continue
		}
		var old, cur string
		var note string
		if x.hasF {
			old, note = entryText(parent, x.from)
		}
		if note == "" && x.hasT {
			cur, note = entryText(tree, x.to)
		}
		if note != "" {
			f.Note = note
			out.Files = append(out.Files, f)
			continue
		}
		f.Lines, f.Adds, f.Dels, f.Truncated = Unified(old, cur)
		if len(f.Lines) > budget {
			f.Lines, f.Truncated = f.Lines[:budget], true
		}
		budget -= len(f.Lines)
		if len(f.Lines) == 0 {
			f.Note = "mode change only"
		}
		out.Files = append(out.Files, f)
	}
	return nil
}

// entryText reads one side of a change as text; note says why it cannot
// be shown (binary, too large, a submodule).
func entryText(t *object.Tree, e object.ChangeEntry) (string, string) {
	if !e.TreeEntry.Mode.IsFile() {
		return "", "not a regular file; no diff shown"
	}
	text, _, err := fileText(t, e.Name)
	switch {
	case errors.Is(err, ErrBinaryConflict):
		return "", fmt.Sprintf("binary file or larger than %d KB; no diff shown", MaxDiffBytes>>10)
	case err != nil:
		return "", "unreadable: " + err.Error()
	}
	return text, ""
}

// CommitDiff returns a commit of the project's repository with its diff
// against its first parent (issue #107). It reads only and never fetches.
func (r *Recorder) CommitDiff(ctx context.Context, projectID int64, commit string) (CommitDiff, error) {
	if _, err := r.store.GetProject(ctx, projectID); err != nil {
		return CommitDiff{}, err
	}
	return r.repos.CommitDiff(projectID, commit)
}
