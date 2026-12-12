package gitrepo

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"copperforge/internal/db"
	"copperforge/internal/store"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

type recEnv struct {
	store *store.Store
	rec   *Recorder
	pid   int64
	wfID  int64
}

func newRecEnv(t *testing.T, p store.Project) *recEnv {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	ctx := context.Background()
	pid, err := st.CreateProject(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	aid, _ := st.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wfID, err := st.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Flow"}, []store.Step{
		{Name: "../Plan it!", AgentID: aid, PromptTemplate: "x"},
		{Name: "Build", AgentID: aid, PromptTemplate: "y"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := New(t.TempDir(), "", "")
	return &recEnv{store: st, rec: NewRecorder(st, m, slog.New(slog.NewTextHandler(io.Discard, nil))), pid: pid, wfID: wfID}
}

// finishedRun creates a run whose first step produced output and whose
// second step failed.
func (e *recEnv) finishedRun(t *testing.T, input string) int64 {
	t.Helper()
	ctx := context.Background()
	id, err := e.store.CreateRun(ctx, e.wfID, "manual", input)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.store.ClaimNextRun(ctx); err != nil {
		t.Fatal(err)
	}
	steps, _ := e.store.ListRunSteps(ctx, id)
	_ = e.store.StartRunStep(ctx, steps[0].ID, "p")
	_ = e.store.FinishRunStep(ctx, id, steps[0].ID, store.StepResult{Status: store.StepSucceeded, Output: "# Plan\n\nDo it."})
	_ = e.store.StartRunStep(ctx, steps[1].ID, "p2")
	_ = e.store.FinishRunStep(ctx, id, steps[1].ID, store.StepResult{Status: store.StepFailed, Error: "boom"})
	if err := e.store.FinishRun(ctx, id, store.RunFailed, `step "Build": boom`, store.StepSkipped); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSaveRunCommitsOutputs(t *testing.T) {
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	id := e.finishedRun(t, "add search\n```go\nx\n```")
	g, err := e.rec.SaveRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if g.Branch != RunBranch(id) || len(g.Commit) != 40 || g.Pushed || g.Error != "" {
		t.Fatalf("result %+v", g)
	}
	run, _ := e.store.GetRun(context.Background(), id)
	if run.GitBranch != g.Branch || run.GitCommit != g.Commit || run.GitSavedAt == nil {
		t.Fatalf("run git fields %+v", run)
	}
	m := e.rec.Manager()
	plan, err := m.ReadFile(e.pid, g.Branch, RunDir(id)+"/01-plan-it.md")
	if err != nil || string(plan) != "# Plan\n\nDo it.\n" {
		t.Fatalf("step file = %q, %v", plan, err)
	}
	if _, err := m.ReadFile(e.pid, g.Branch, RunDir(id)+"/02-build.md"); err == nil {
		t.Fatal("a step without output should not get a file")
	}
	readme, _ := m.ReadFile(e.pid, g.Branch, RunDir(id)+"/README.md")
	for _, want := range []string{"# Run #", "- Status: failed", "````\nadd search", "[01-plan-it.md](01-plan-it.md)", "| 2 | Build | Dev |", "**Error:**"} {
		if !strings.Contains(string(readme), want) {
			t.Errorf("README missing %q:\n%s", want, readme)
		}
	}
	events, _ := e.store.ListEvents(context.Background(), store.EventFilter{RunID: id})
	found := false
	for _, ev := range events {
		found = found || ev.Kind == "run.git_saved"
	}
	if !found {
		t.Fatal("no run.git_saved event")
	}
}

// TestPushRunOnlyOnRequest checks that saving a run never pushes it, even
// with pushing allowed, and that PushRun does (issue #20).
func TestPushRunOnlyOnRequest(t *testing.T) {
	ctx := context.Background()
	remote := newRemote(t, true)
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main", RepoURL: remote, GitPush: true})
	if err := e.store.SetProjectToken(ctx, e.pid, "tok-123"); err != nil {
		t.Fatal(err)
	}
	id := e.finishedRun(t, "x")
	if _, err := e.rec.PushRun(ctx, id); !errors.Is(err, ErrNotSaved) {
		t.Fatalf("push before save: %v", err)
	}
	g, err := e.rec.SaveRun(ctx, id)
	if err != nil || g.Pushed {
		t.Fatalf("%+v %v", g, err)
	}
	repo, _ := git.PlainOpen(remote)
	if _, err := repo.Reference(plumbing.NewBranchReferenceName(RunBranch(id)), false); err == nil {
		t.Fatal("saving pushed the run")
	}
	g, err = e.rec.PushRun(ctx, id)
	if err != nil || !g.Pushed {
		t.Fatalf("push: %+v %v", g, err)
	}
	if c := commitOf(t, remote, "refs/heads/"+RunBranch(id)); c.Hash.String() != g.Commit {
		t.Fatal("not pushed")
	}
	// Saving again without changes keeps the pushed state.
	if g2, _ := e.rec.SaveRun(ctx, id); !g2.Pushed {
		t.Fatal("unchanged re-save lost the pushed state")
	}
	evs, _ := e.store.ListEvents(ctx, store.EventFilter{})
	found := false
	for _, ev := range evs {
		if ev.Kind == "run.pushed" {
			found = true
		}
		if strings.Contains(ev.Message, "tok-123") {
			t.Fatalf("token leaked into %q", ev.Message)
		}
	}
	if !found {
		t.Fatal("no run.pushed event")
	}

	// Pushing turned off on the project: refused.
	p, _ := e.store.GetProject(ctx, e.pid)
	p.GitPush = false
	_ = e.store.UpdateProject(ctx, p)
	if _, err := e.rec.PushRun(ctx, id); !errors.Is(err, ErrPushNotAllowed) {
		t.Fatalf("push with pushing off: %v", err)
	}
}

func TestSaveRunSkipsRunsWithoutOutput(t *testing.T) {
	e := newRecEnv(t, store.Project{Name: "Shop", DefaultBranch: "main"})
	ctx := context.Background()
	id, _ := e.store.CreateRun(ctx, e.wfID, "manual", "x")
	if _, err := e.rec.SaveRun(ctx, id); !errors.Is(err, ErrRunActive) {
		t.Fatalf("queued run: err = %v", err)
	}
	_ = e.store.FinishRun(ctx, id, store.RunCanceled, "Canceled by user", store.StepCanceled)
	if _, err := e.rec.SaveRun(ctx, id); !errors.Is(err, ErrNothingToSave) {
		t.Fatalf("empty run: err = %v", err)
	}
	if st, _ := e.rec.Manager().Status(ProjectRepo(store.Project{ID: e.pid, DefaultBranch: "main"}, store.ProjectSecrets{})); st.Exists {
		t.Fatal("an empty run should not create a repository")
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{"../Plan it!": "plan-it", "Ünïcode": "n-code", "***": "step", "Review & Ship v2": "review-ship-v2"} {
		if got := slug(in); got != want {
			t.Errorf("slug(%q) = %q, want %q", in, got, want)
		}
	}
}
