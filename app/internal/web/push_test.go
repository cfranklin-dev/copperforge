package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// TestPushNeedsConfirmation checks that finished runs are saved but never
// pushed on their own, and that the run page's confirmed Push action is the
// only way to push (issue #20).
func TestPushNeedsConfirmation(t *testing.T) {
	serveGitOverHTTPS(t)
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	src := docsRepo(t)
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "master",
		RepoURL: "https://git.example.invalid" + src, GitPush: true})
	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 4000})
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "W"}, []store.Step{{Name: "Plan", AgentID: aid, PromptTemplate: "x"}})
	e.startEngine()
	runID, _ := e.store.CreateRun(ctx, wid, "manual", "x")
	e.srv.engine.Notify()
	e.waitRun(runID, store.RunSucceeded)
	r := e.waitGit(runID)
	if r.GitCommit == "" || r.GitPushed {
		t.Fatalf("run git = %+v", r)
	}
	branch := plumbing.NewBranchReferenceName("agentflow/run-" + itoa(runID))
	remote, _ := git.PlainOpen(src)
	if _, err := remote.Reference(branch, false); err == nil {
		t.Fatal("the run was pushed without confirmation")
	}
	page := a.get("/runs/" + itoa(runID)).Body.String()
	if !strings.Contains(page, "Push to remote…") || !strings.Contains(page, `hx-confirm="Push agentflow/run-`+itoa(runID)) {
		t.Fatal("run page offers no confirmed push")
	}

	// Without confirm=yes the push is refused.
	if rec := a.post("/runs/"+itoa(runID)+"/push", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed push: %d", rec.Code)
	}
	if _, err := remote.Reference(branch, false); err == nil {
		t.Fatal("an unconfirmed request pushed")
	}
	if rec := a.post("/runs/"+itoa(runID)+"/push", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("push: %d %s", rec.Code, rec.Body)
	}
	ref, err := remote.Reference(branch, false)
	if err != nil || ref.Hash().String() != r.GitCommit {
		t.Fatalf("remote branch: %v %v", ref, err)
	}
	if r, _ := e.store.GetRun(ctx, runID); !r.GitPushed {
		t.Fatal("run not marked pushed")
	}
	if page := a.get("/runs/" + itoa(runID)).Body.String(); strings.Contains(page, "Push to remote…") || !strings.Contains(page, ">pushed</span>") {
		t.Fatal("pushed run still offers a push")
	}

	// With pushing off the button is gone.
	p, _ := e.store.GetProject(ctx, pid)
	p.GitPush = false
	_ = e.store.UpdateProject(ctx, p)
	run2, _ := e.store.CreateRun(ctx, wid, "manual", "y")
	e.srv.engine.Notify()
	e.waitRun(run2, store.RunSucceeded)
	e.waitGit(run2)
	if page := a.get("/runs/" + itoa(run2)).Body.String(); strings.Contains(page, "Push to remote…") {
		t.Fatal("push offered with pushing off")
	}
}
