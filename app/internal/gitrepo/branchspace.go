package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// MCPBranchPrefix starts the branches that hold file changes made through
// the MCP server (issue #174).
const MCPBranchPrefix = "agentflow/mcp-"

// BranchWorkspace gives the MCP server's file tools a branch of a project
// (issue #174). Writes are collected and become one commit with Commit,
// only on an agentflow/mcp- branch; nothing here ever pushes.
type BranchWorkspace struct {
	rec    *Recorder
	proj   Project
	branch string
	commit string // what is read: the branch's tip, else dev's
	exists bool
	pend   map[string]store.RunChange
}

// ForBranch opens a branch at its tip: the default branch, prod, or an
// agentflow/ branch. A missing agentflow/mcp- branch opens at the default
// branch's tip and is created by Commit; any other missing branch is
// ErrBranchNotFound.
func (r *Recorder) ForBranch(ctx context.Context, projectID int64, branch string) (*BranchWorkspace, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	w := &BranchWorkspace{rec: r, proj: proj, branch: branch, pend: map[string]store.RunChange{}}
	repo, c, err := r.repos.branchCommit(projectID, branch)
	if err != nil {
		return nil, err
	}
	if c != nil {
		w.commit, w.exists = c.Hash.String(), true
		return w, nil
	}
	isDev := branch == proj.DefaultBranch
	if !isDev && !strings.HasPrefix(branch, MCPBranchPrefix) {
		return nil, ErrBranchNotFound
	}
	if repo != nil && !isDev {
		if _, c, err = r.repos.branchCommit(projectID, proj.DefaultBranch); err != nil {
			return nil, err
		}
		if c != nil {
			w.commit = c.Hash.String()
			return w, nil
		}
	}
	// First use of the repository: create or fetch it.
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Resolve(tctx, proj, MCPBranchPrefix+"base", "")
	r.PinHostKey(context.WithoutCancel(ctx), proj.ID, res.HostKey)
	if err != nil {
		return nil, err
	}
	w.commit = res.Commit
	return w, nil
}

// Tip returns the commit the workspace reads ("" = an empty repository).
func (w *BranchWorkspace) Tip() string { return w.commit }

// List implements repotools.Workspace.
func (w *BranchWorkspace) List(_ context.Context, dir string) ([]string, error) {
	dir, err := CleanDir(dir)
	if err != nil {
		return nil, err
	}
	files, err := w.rec.repos.ListAt(w.proj.ID, w.commit, dir)
	if err != nil {
		return nil, err
	}
	return overlay(files, w.pend, dir), nil
}

// Read implements repotools.Workspace.
func (w *BranchWorkspace) Read(_ context.Context, name string) (string, error) {
	name, err := CleanPath(name)
	if err != nil {
		return "", err
	}
	if c, ok := w.pend[name]; ok {
		if c.Deleted {
			return "", repotools.ErrNotFound
		}
		return c.Content, nil
	}
	return w.rec.readText(w.proj.ID, w.commit, name)
}

// Write implements repotools.Workspace.
func (w *BranchWorkspace) Write(_ context.Context, name, content string) error {
	name, err := writablePath(name)
	if err != nil {
		return err
	}
	if err := w.rec.repos.CheckWritable(w.proj.ID, w.commit, name); err != nil {
		return err
	}
	w.pend[name] = store.RunChange{Path: name, Content: content}
	return nil
}

// Delete implements repotools.Workspace.
func (w *BranchWorkspace) Delete(ctx context.Context, name string) error {
	name, err := writablePath(name)
	if err != nil {
		return err
	}
	if _, err := w.Read(ctx, name); err != nil && !errors.Is(err, ErrNotText) {
		return err
	}
	w.pend[name] = store.RunChange{Path: name, Deleted: true}
	return nil
}

// Commit commits the collected writes to the branch as one commit.
func (w *BranchWorkspace) Commit(ctx context.Context, message string) (Result, error) {
	if !strings.HasPrefix(w.branch, MCPBranchPrefix) {
		return Result{}, fmt.Errorf("only %s… branches can be committed to", MCPBranchPrefix)
	}
	changes := make([]Change, 0, len(w.pend))
	for _, c := range w.pend {
		changes = append(changes, Change{Path: c.Path, Content: []byte(c.Content), Deleted: c.Deleted})
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	ctx, cancel := context.WithTimeout(ctx, w.rec.Timeout)
	defer cancel()
	return w.rec.repos.CommitChanges(ctx, w.proj, w.branch, w.commit, changes, message)
}
