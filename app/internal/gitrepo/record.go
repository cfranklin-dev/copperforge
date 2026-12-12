package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/forgejo"
	"copperforge/internal/store"
)

// Recorder saves finished runs to their project's repository.
type Recorder struct {
	store   *store.Store
	repos   *Manager
	log     *slog.Logger
	Timeout time.Duration // bound on fetch + commit + push
}

// NewRecorder returns a recorder writing through m.
func NewRecorder(st *store.Store, m *Manager, log *slog.Logger) *Recorder {
	return &Recorder{store: st, repos: m, log: log, Timeout: 2 * time.Minute}
}

// Manager returns the underlying repository manager.
func (r *Recorder) Manager() *Manager { return r.repos }

// ErrNothingToSave is returned for runs that produced no output.
var ErrNothingToSave = errors.New("the run produced no output to save")

// ErrRunActive is returned for runs that have not finished.
var ErrRunActive = errors.New("the run has not finished")

// RecordRun saves a finished run, logging instead of returning errors. The
// engine calls it after every run ends.
func (r *Recorder) RecordRun(ctx context.Context, runID int64) {
	if _, err := r.SaveRun(ctx, runID); err != nil && !errors.Is(err, ErrNothingToSave) {
		r.log.Warn("save run to repository", "run", runID, "err", err)
	}
}

// ProjectRepo converts a stored project and its secrets for this package.
func ProjectRepo(p store.Project, sec store.ProjectSecrets) Project {
	return Project{
		ID: p.ID, Name: p.Name, DefaultBranch: p.DefaultBranch, AllowPush: p.GitPush,
		Remote: Remote{URL: p.RepoURL, Username: p.GitUsername, Token: sec.Token, SSHKey: sec.SSHPrivateKey, HostKey: p.SSHHostKey},
	}
}

// LoadProject loads a project with its credentials.
func (r *Recorder) LoadProject(ctx context.Context, id int64) (store.Project, Project, error) {
	p, err := r.store.GetProject(ctx, id)
	if err != nil {
		return p, Project{}, err
	}
	sec, err := r.store.GetProjectSecrets(ctx, id)
	if err != nil {
		return p, Project{}, err
	}
	if sec.Token == "" && p.RepoURL != "" {
		// Fall back to the global Forgejo token (issue #27), but only for a
		// repository on that instance, so the token never goes elsewhere.
		f, err := r.store.Forgejo(ctx)
		if err != nil {
			return p, Project{}, err
		}
		if f.Enabled() && forgejo.TokenFor(f.URL, p.RepoURL) {
			sec.Token = f.Token
		}
	}
	return p, ProjectRepo(p, sec), nil
}

// PinHostKey stores a host key learned during an operation.
func (r *Recorder) PinHostKey(ctx context.Context, projectID int64, hostKey string) {
	if hostKey == "" {
		return
	}
	if err := r.store.SetProjectHostKey(ctx, projectID, hostKey); err != nil {
		r.log.Warn("pin SSH host key", "project", projectID, "err", err)
		return
	}
	host, fp := HostKeyFingerprint(hostKey)
	_ = r.store.AddEvent(ctx, 0, "info", "git.host_key_pinned", fmt.Sprintf("Pinned SSH host key %s for %s", fp, host))
}

// SaveRun commits the outputs of a finished run to branch agentflow/run-<id>.
// It never pushes (see PushRun). Git problems are recorded on the run; they
// never change the run's own status.
func (r *Recorder) SaveRun(ctx context.Context, runID int64) (store.RunGit, error) {
	run, err := r.store.GetRun(ctx, runID)
	if err != nil {
		return store.RunGit{}, err
	}
	if run.Active() {
		return store.RunGit{}, ErrRunActive
	}
	steps, err := r.store.ListRunSteps(ctx, runID)
	if err != nil {
		return store.RunGit{}, err
	}
	files := RunFiles(run, steps)
	if files == nil {
		return store.RunGit{}, ErrNothingToSave
	}
	_, proj, err := r.LoadProject(ctx, run.ProjectID)
	if err != nil {
		return store.RunGit{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	// An import or reconcile that continues an earlier run keeps that run's
	// work even when it changed no file itself (issues #170, #178).
	base := ""
	if run.Trigger == store.TriggerImport || run.Trigger == store.TriggerReconcile {
		base = run.RepoBase
	}
	res, saveErr := r.repos.Save(ctx, proj, Commit{
		Base:    base,
		Branch:  RunBranch(run.ID),
		Dir:     RunDir(run.ID),
		Files:   files,
		Message: commitMessage(run),
	})
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)

	// A pushed run stays pushed only while its branch is unchanged.
	g := store.RunGit{Branch: res.Branch, Commit: res.Commit, Pushed: run.GitPushed && run.GitCommit == res.Commit, Error: res.Warning}
	if saveErr != nil {
		g = store.RunGit{Error: saveErr.Error()}
	}
	if err := r.store.SetRunGit(bg, run.ID, g); err != nil {
		return g, err
	}

	switch {
	case saveErr != nil:
		_ = r.store.AddEvent(bg, run.ID, "error", "run.git_failed", fmt.Sprintf("Run #%d could not be saved to the repository: %s", run.ID, saveErr))
	case res.Warning != "":
		_ = r.store.AddEvent(bg, run.ID, "warn", "run.git_warning", fmt.Sprintf("Run #%d saved to %s at %s, with problems: %s", run.ID, res.Branch, short(res.Commit), res.Warning))
	case res.Changed:
		_ = r.store.AddEvent(bg, run.ID, "info", "run.git_saved", fmt.Sprintf("Run #%d saved to %s (%s)", run.ID, res.Branch, short(res.Commit)))
	}
	return g, saveErr
}

// ErrNotSaved is returned when pushing a run whose branch was never saved.
var ErrNotSaved = errors.New("the run has not been saved to the repository yet")

// PushRun pushes a finished run's branch to the project's remote. It is
// called only from the run page, after a person confirmed the push
// (issue #20); nothing else pushes.
func (r *Recorder) PushRun(ctx context.Context, runID int64) (store.RunGit, error) {
	run, err := r.store.GetRun(ctx, runID)
	if err != nil {
		return store.RunGit{}, err
	}
	if run.Active() {
		return store.RunGit{}, ErrRunActive
	}
	if run.GitCommit == "" {
		return store.RunGit{}, ErrNotSaved
	}
	_, proj, err := r.LoadProject(ctx, run.ProjectID)
	if err != nil {
		return store.RunGit{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Push(ctx, proj, RunBranch(run.ID))
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	g := store.RunGit{Branch: run.GitBranch, Commit: run.GitCommit, Pushed: run.GitPushed}
	if err != nil {
		_ = r.store.AddEvent(bg, run.ID, "error", "run.push_failed", fmt.Sprintf("Run #%d: pushing %s failed: %s", run.ID, RunBranch(run.ID), err))
		return g, err
	}
	g.Branch, g.Commit, g.Pushed, g.Error = res.Branch, res.Commit, true, ""
	if err := r.store.SetRunGit(bg, run.ID, g); err != nil {
		return g, err
	}
	_ = r.store.AddEvent(bg, run.ID, "info", "run.pushed", fmt.Sprintf("Run #%d: %s pushed to the remote at %s (confirmed by a person)", run.ID, res.Branch, short(res.Commit)))
	return g, nil
}

// RunDir is the directory holding a run's files inside the repository.
func RunDir(runID int64) string { return ".agentflow/runs/" + strconv.FormatInt(runID, 10) }

// RunFiles renders a run as files: a README summary plus one Markdown file
// per step that produced output. It returns nil when no step has output.
// File names come from step positions and a sanitised slug, never from raw
// user input.
func RunFiles(run store.Run, steps []store.RunStep) []File {
	var files []File
	stepFile := map[int64]string{}
	for _, st := range steps {
		if st.Output == "" {
			continue
		}
		name := fmt.Sprintf("%02d-%s.md", st.Position, slug(st.Name))
		stepFile[st.ID] = name
		files = append(files, File{Name: name, Content: []byte(ensureNewline(st.Output))})
	}
	if len(files) == 0 {
		return nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Run #%d: %s\n\n", run.ID, oneLine(run.WorkflowName))
	fmt.Fprintf(&b, "- Project: %s\n", oneLine(run.ProjectName))
	fmt.Fprintf(&b, "- Status: %s\n", run.Status)
	fmt.Fprintf(&b, "- Trigger: %s\n", run.Trigger)
	fmt.Fprintf(&b, "- Created: %s\n", run.CreatedAt.UTC().Format(time.RFC3339))
	if run.FinishedAt != nil {
		fmt.Fprintf(&b, "- Finished: %s\n", run.FinishedAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "- Tokens: %d in (%d uncached, %d cache read, %d cache write) / %d out\n",
		run.TotalInput(), run.InputTokens, run.CacheReadTokens, run.CacheWriteTokens, run.OutputTokens)
	if run.Error != "" {
		fmt.Fprintf(&b, "\n**Error:** %s\n", oneLine(run.Error))
	}
	if strings.TrimSpace(run.Input) != "" {
		b.WriteString("\n## Input\n\n")
		b.WriteString(fenced(run.Input))
	}
	if len(run.Variables) > 0 {
		names := make([]string, 0, len(run.Variables))
		for k := range run.Variables {
			names = append(names, k)
		}
		sort.Strings(names)
		b.WriteString("\n## Variables\n\n| Name | Value |\n|---|---|\n")
		for _, k := range names {
			fmt.Fprintf(&b, "| %s | %s |\n", cell(k), cell(run.Variables[k]))
		}
	}
	b.WriteString("\n## Steps\n\n| # | Step | Agent | Model | Status | Output |\n|---|---|---|---|---|---|\n")
	for _, st := range steps {
		out := "—"
		if f := stepFile[st.ID]; f != "" {
			out = "[" + f + "](" + f + ")"
		}
		model, agent := st.Model, st.AgentName
		if st.NoModel() {
			model, agent = "—", st.Kind+" step"
		}
		if st.ServedModel != "" && st.ServedModel != st.Model {
			model += " (served by " + st.ServedModel + ")"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | %s | %s | %s |\n", st.Position, cell(st.Name), cell(agent), cell(model), st.Status, out)
	}
	return append([]File{{Name: "README.md", Content: []byte(b.String())}}, files...)
}

func commitMessage(run store.Run) string {
	return fmt.Sprintf("Run #%d of %s: %s\n\nProject: %s\nTrigger: %s\nAgentFlow-Run: %d\n",
		run.ID, oneLine(run.WorkflowName), run.Status, oneLine(run.ProjectName), run.Trigger, run.ID)
}

// slug turns a step name into a safe file name fragment.
func slug(s string) string { return slugOr(s, "step") }

// slugOr returns s in lower case with runs of other characters as single
// dashes, at most about 40 characters, or fallback when nothing is left.
func slugOr(s, fallback string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return fallback
	}
	return out
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func cell(s string) string { return strings.ReplaceAll(oneLine(s), "|", `\|`) }

func ensureNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

// fenced wraps text in a code fence longer than any backtick run inside it.
func fenced(s string) string {
	longest, run := 0, 0
	for _, r := range s {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	fence := strings.Repeat("`", max(3, longest+1))
	return fence + "\n" + ensureNewline(s) + fence + "\n"
}

func short(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}
