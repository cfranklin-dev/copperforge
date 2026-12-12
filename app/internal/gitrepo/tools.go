package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"copperforge/internal/forge"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

// ChatBranch returns the branch that holds a chat's repository changes.
func ChatBranch(chatID int64) string { return "agentflow/chat-" + strconv.FormatInt(chatID, 10) }

// readText reads a file at commit as text for a tool.
func (r *Recorder) readText(projectID int64, commit, name string) (string, error) {
	b, err := r.repos.ReadAt(projectID, commit, name)
	if errors.Is(err, ErrFileNotFound) {
		return "", repotools.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !utf8.Valid(b) {
		return "", ErrNotText
	}
	return string(b), nil
}

// RunWorkspace gives a run step's tools the repository as the run sees it:
// the run branch (once a commit step created it) or the run's pinned base
// commit, with the run's pending changes on top. Writes become pending
// changes of the step; they are committed only by a commit step.
type RunWorkspace struct {
	rec    *Recorder
	run    store.Run
	stepID int64
	proj   Project
	commit string
}

// ForStep opens the workspace for a run step. The base commit is fetched and
// pinned on the run the first time, so every step of the run reads the same
// base even if the remote moves on.
func (r *Recorder) ForStep(ctx context.Context, run store.Run, stepID int64) (repotools.Workspace, error) {
	// The caller's run may predate the pin set by an earlier step of the
	// same pass, so read it fresh.
	run, err := r.store.GetRun(ctx, run.ID)
	if err != nil {
		return nil, err
	}
	_, proj, err := r.LoadProject(ctx, run.ProjectID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Resolve(ctx, proj, RunBranch(run.ID), run.RepoBase)
	r.PinHostKey(context.WithoutCancel(ctx), proj.ID, res.HostKey)
	if err != nil {
		return nil, err
	}
	if !res.Branch && run.RepoBase == "" && res.Commit != "" {
		bg := context.WithoutCancel(ctx)
		if err := r.store.SetRunRepoBase(bg, run.ID, res.Commit); err != nil {
			return nil, err
		}
		// Only the first pin is kept; use whichever won.
		if fresh, err := r.store.GetRun(bg, run.ID); err == nil && fresh.RepoBase != "" {
			run, res.Commit = fresh, fresh.RepoBase
		}
	}
	if res.Warning != "" {
		r.log.Warn("repository tools: using last fetched base", "run", run.ID, "warning", res.Warning)
	}
	return &RunWorkspace{rec: r, run: run, stepID: stepID, proj: proj, commit: res.Commit}, nil
}

func (w *RunWorkspace) pending(ctx context.Context) (map[string]store.RunChange, error) {
	changes, err := w.rec.store.PendingChanges(ctx, w.run.ID)
	if err != nil {
		return nil, err
	}
	m := make(map[string]store.RunChange, len(changes))
	for _, c := range changes {
		m[c.Path] = c
	}
	return m, nil
}

// List implements repotools.Workspace.
func (w *RunWorkspace) List(ctx context.Context, dir string) ([]string, error) {
	dir, err := CleanDir(dir)
	if err != nil {
		return nil, err
	}
	files, err := w.rec.repos.ListAt(w.proj.ID, w.commit, dir)
	if err != nil {
		return nil, err
	}
	pend, err := w.pending(ctx)
	if err != nil {
		return nil, err
	}
	return overlay(files, pend, dir), nil
}

// overlay applies pending changes to a file list below dir.
func overlay(files []string, pend map[string]store.RunChange, dir string) []string {
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f] = true
	}
	for p, c := range pend {
		if dir != "" && !strings.HasPrefix(p, dir+"/") {
			continue
		}
		set[p] = !c.Deleted
	}
	out := make([]string, 0, len(set))
	for f, ok := range set {
		if ok {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// Read implements repotools.Workspace.
func (w *RunWorkspace) Read(ctx context.Context, name string) (string, error) {
	name, err := CleanPath(name)
	if err != nil {
		return "", err
	}
	pend, err := w.pending(ctx)
	if err != nil {
		return "", err
	}
	if c, ok := pend[name]; ok {
		if c.Deleted {
			return "", repotools.ErrNotFound
		}
		if c.Binary() { // downloaded (issue #154)
			return "", ErrNotText
		}
		return c.Content, nil
	}
	return w.rec.readText(w.proj.ID, w.commit, name)
}

// ComposeDir holds the compose files Copperforge compiles from a project's
// container template (issue #143; compose.Dir, kept here to avoid an
// import cycle).
const ComposeDir = ".copperforge"

// writablePath is CleanPath for the repository tools' writes and deletes:
// the compiled compose files are Copperforge's too (issue #143), so agents
// propose a template instead of editing them.
func writablePath(name string) (string, error) {
	clean, err := CleanPath(name)
	if err != nil {
		return "", err
	}
	if clean == ComposeDir || strings.HasPrefix(clean, ComposeDir+"/") {
		return "", errors.New("the " + ComposeDir + " directory holds the compose files Copperforge compiles from the container template and cannot be changed: propose a template change instead (propose_container_template, or ask an administrator to edit the Docker tab)")
	}
	return clean, nil
}

// writable checks a path to write. A docs run publishes its changes without
// a review (issue #180), so it may write only the documentation.
func (w *RunWorkspace) writable(name string) (string, error) {
	name, err := writablePath(name)
	if err != nil {
		return "", err
	}
	if (w.run.Trigger == store.TriggerDocs || w.run.WorkflowName == profile.DocsWorkflowName) && !strings.HasPrefix(name, profile.DocsDir+"/") {
		return "", fmt.Errorf("documentation runs can only change files in %s/", profile.DocsDir)
	}
	return name, nil
}

// Write implements repotools.Workspace. Writes that would replace a
// directory, symlink or submodule, or go beneath a file, are refused here
// rather than when the changes are committed.
func (w *RunWorkspace) Write(ctx context.Context, name, content string) error {
	name, err := w.writable(name)
	if err != nil {
		return err
	}
	pend, err := w.pending(ctx)
	if err != nil {
		return err
	}
	for p, c := range pend {
		if c.Deleted {
			continue
		}
		if strings.HasPrefix(name, p+"/") {
			return fmt.Errorf("%s is a file, not a directory", p)
		}
		if strings.HasPrefix(p, name+"/") {
			return fmt.Errorf("%s is a directory", name)
		}
	}
	if _, ok := pend[name]; !ok || pend[name].Deleted {
		if err := w.rec.repos.CheckWritable(w.proj.ID, w.commit, name); err != nil {
			return err
		}
	}
	return w.rec.store.AddRunChange(ctx, w.run.ID, w.stepID, name, content, false)
}

// Delete implements repotools.Workspace.
func (w *RunWorkspace) Delete(ctx context.Context, name string) error {
	name, err := w.writable(name)
	if err != nil {
		return err
	}
	if _, err := w.Read(ctx, name); err != nil {
		return err
	}
	return w.rec.store.AddRunChange(ctx, w.run.ID, w.stepID, name, "", true)
}

// ChatWorkspace gives the chat's tools a project's repository. It
// reads the chat's own branch when it exists, else the project's base.
// Writes are committed straight to the chat branch (never pushed), one
// commit per change.
type ChatWorkspace struct {
	rec    *Recorder
	chatID int64
	proj   Project

	mu     sync.Mutex
	commit string
}

// ForChat opens the workspace for a chat about a project.
func (r *Recorder) ForChat(ctx context.Context, projectID, chatID int64) (*ChatWorkspace, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Resolve(tctx, proj, ChatBranch(chatID), "")
	r.PinHostKey(context.WithoutCancel(ctx), proj.ID, res.HostKey)
	if err != nil {
		return nil, err
	}
	return &ChatWorkspace{rec: r, chatID: chatID, proj: proj, commit: res.Commit}, nil
}

func (w *ChatWorkspace) head() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.commit
}

// List implements repotools.Workspace.
func (w *ChatWorkspace) List(ctx context.Context, dir string) ([]string, error) {
	dir, err := CleanDir(dir)
	if err != nil {
		return nil, err
	}
	return w.rec.repos.ListAt(w.proj.ID, w.head(), dir)
}

// Read implements repotools.Workspace.
func (w *ChatWorkspace) Read(ctx context.Context, name string) (string, error) {
	name, err := CleanPath(name)
	if err != nil {
		return "", err
	}
	return w.rec.readText(w.proj.ID, w.head(), name)
}

// Write implements repotools.Workspace.
func (w *ChatWorkspace) Write(ctx context.Context, name, content string) error {
	return w.commitChange(ctx, Change{Path: name, Content: []byte(content)}, "Write")
}

// Delete implements repotools.Workspace.
func (w *ChatWorkspace) Delete(ctx context.Context, name string) error {
	if _, err := w.Read(ctx, name); err != nil {
		return err
	}
	return w.commitChange(ctx, Change{Path: name, Deleted: true}, "Delete")
}

func (w *ChatWorkspace) commitChange(ctx context.Context, c Change, verb string) error {
	clean, err := writablePath(c.Path)
	if err != nil {
		return err
	}
	c.Path = clean
	w.mu.Lock()
	defer w.mu.Unlock()
	msg := fmt.Sprintf("%s %s\n\nChanged from Copperforge chat #%d.\nAgentFlow-Chat: %d\n", verb, clean, w.chatID, w.chatID)
	res, err := w.rec.repos.CommitChanges(ctx, w.proj, ChatBranch(w.chatID), w.commit, []Change{c}, msg)
	if err != nil {
		return err
	}
	w.commit = res.Commit
	if res.Changed {
		_ = w.rec.store.AddEvent(context.WithoutCancel(ctx), 0, "info", "chat.repo_changed",
			fmt.Sprintf("Chat #%d: %s %s on %s (%s)", w.chatID, strings.ToLower(verb), clean, res.Branch, short(res.Commit)))
	}
	return nil
}

// CommitRun commits a run's pending repository changes to its branch
// agentflow/run-<id> for a commit step (issue #19), on top of the branch tip
// or, before the branch exists, the run's pinned base commit. It never
// pushes. With nothing pending it commits nothing and says so. It returns a
// summary for the step's output.
func (r *Recorder) CommitRun(ctx context.Context, runID int64, message string) (string, error) {
	run, err := r.store.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	pend, err := r.store.PendingChanges(ctx, runID)
	if err != nil {
		return "", err
	}
	if len(pend) == 0 {
		return "Nothing to commit: this run has no pending repository changes.", nil
	}
	_, proj, err := r.LoadProject(ctx, run.ProjectID)
	if err != nil {
		return "", err
	}
	changes := make([]Change, 0, len(pend))
	var upTo int64
	for _, c := range pend {
		changes = append(changes, Change{Path: c.Path, Content: []byte(c.Content), Deleted: c.Deleted})
		upTo = max(upTo, c.ID)
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.CommitChanges(tctx, proj, RunBranch(run.ID), run.RepoBase, changes, message)
	if err != nil {
		return "", err
	}
	bg := context.WithoutCancel(ctx)
	if err := r.store.MarkChangesCommitted(bg, run.ID, upTo, res.Commit); err != nil {
		return "", err
	}
	if err := r.store.AddTicketCommit(bg, run, res.Commit, store.TicketCommitChange); err != nil { // issue #120: bookkeeping only
		r.log.Warn("record ticket commit", "run", run.ID, "err", err)
	}
	var b strings.Builder
	if res.Changed {
		fmt.Fprintf(&b, "Committed %d file change(s) to %s at %s:\n\n", len(pend), res.Branch, short(res.Commit))
		_ = r.store.AddEvent(bg, run.ID, "info", "run.committed",
			fmt.Sprintf("Run #%d committed %d file change(s) to %s (%s)", run.ID, len(pend), res.Branch, short(res.Commit)))
	} else {
		fmt.Fprintf(&b, "The changes match %s at %s already; no new commit.\n\n", res.Branch, short(res.Commit))
	}
	for _, c := range pend {
		verb := "write"
		if c.Deleted {
			verb = "delete"
		}
		fmt.Fprintf(&b, "- %s `%s`\n", verb, c.Path)
	}
	return b.String(), nil
}

// Forge returns a client for the issues and pull requests of a project's
// remote (issue #24), authenticated with the project's access token. It
// returns nil and no error when the project has no remote on a supported
// forge.
func (r *Recorder) Forge(ctx context.Context, projectID int64) (*forge.Client, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if proj.Remote.URL == "" {
		return nil, nil
	}
	c, err := forge.New(proj.Remote.URL, proj.Remote.Token)
	if errors.Is(err, forge.ErrUnsupported) {
		return nil, nil
	}
	return c, err
}
