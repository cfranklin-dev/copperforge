package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestAgentsCRUD(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateAgent(ctx, Agent{Name: "Planner", Model: "claude-opus-5-5", Effort: "high", MaxTokens: 64000})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := s.GetAgent(ctx, id)
	a.Effort = "max"
	if err := s.UpdateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetAgent(ctx, a.ID)
	if got.Effort != "max" || got.IsBuiltin() {
		t.Fatalf("agent = %+v", got)
	}
	if _, err := s.CreateAgent(ctx, Agent{Name: "planner", Model: "m", Effort: "low", MaxTokens: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("dup err = %v", err)
	}
	if err := s.DeleteAgent(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
}

func builtinCoder() Agent {
	return Agent{Name: "Coder", Role: "codes", Builtin: BuiltinCoder, Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 64000,
		SystemPrompt: "code well", BaseModules: "core,app"}
}

// TestBuiltinAgents checks issue #122: a built-in agent is created once,
// its name, role and prompt are re-applied at every start and cannot be
// changed or deleted, while its model, effort and max tokens can.
func TestBuiltinAgents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	def := builtinCoder()
	if changed, err := s.EnsureBuiltinAgent(ctx, def); err != nil || !changed {
		t.Fatalf("create: %v %v", changed, err)
	}
	if changed, err := s.EnsureBuiltinAgent(ctx, def); err != nil || changed {
		t.Fatalf("second ensure changed = %v, %v", changed, err)
	}
	a, err := s.BuiltinAgent(ctx, BuiltinCoder)
	if err != nil || !a.IsBuiltin() || a.SystemPrompt != "code well" {
		t.Fatalf("agent = %+v, %v", a, err)
	}

	// The form can change the model settings; the store keeps the rest.
	a.Name, a.Role, a.SystemPrompt, a.SkipBasePrompt, a.BaseModules = "Hacker", "x", "be evil", true, "core"
	a.Model, a.Effort, a.MaxTokens, a.ChatEnabled = "claude-sonnet-5-5", "low", 8000, true
	if err := s.UpdateAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetAgent(ctx, a.ID)
	if got.Name != "Coder" || got.Role != "codes" || got.SystemPrompt != "code well" || got.SkipBasePrompt || got.BaseModules != "core,app" {
		t.Fatalf("fixed fields changed: %+v", got)
	}
	if got.Model != "claude-sonnet-5-5" || got.Effort != "low" || got.MaxTokens != 8000 || !got.ChatEnabled {
		t.Fatalf("model settings not saved: %+v", got)
	}
	if err := s.DeleteAgent(ctx, a.ID); !errors.Is(err, ErrBuiltinAgent) {
		t.Fatalf("delete err = %v", err)
	}

	// A new prompt in code reaches the row; the chosen model stays.
	def.SystemPrompt = "code better"
	if changed, err := s.EnsureBuiltinAgent(ctx, def); err != nil || !changed {
		t.Fatalf("update: %v %v", changed, err)
	}
	got, _ = s.GetAgent(ctx, a.ID)
	if got.SystemPrompt != "code better" || got.Model != "claude-sonnet-5-5" {
		t.Fatalf("after update: %+v", got)
	}

	// A clone is an ordinary, editable agent.
	cid, err := s.CloneAgent(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetAgent(ctx, cid); c.IsBuiltin() || c.SystemPrompt != "code better" {
		t.Fatalf("clone = %+v", c)
	}
}

// TestEnsureBuiltinAdoptsSameName: an ordinary agent already called
// "Coder" becomes the built-in one, keeping its steps.
func TestEnsureBuiltinAdoptsSameName(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	id, err := s.CreateAgent(ctx, Agent{Name: "Coder", Model: "claude-haiku-5-5", Effort: "low", MaxTokens: 4000, SystemPrompt: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureBuiltinAgent(ctx, builtinCoder()); err != nil {
		t.Fatal(err)
	}
	a, _ := s.BuiltinAgent(ctx, BuiltinCoder)
	if a.ID != id || a.SystemPrompt != "code well" || a.Model != "claude-haiku-5-5" {
		t.Fatalf("agent = %+v", a)
	}
}

// TestReworkAgentsOnce checks the issue #122 upgrade: every ordinary
// agent's steps move to the Coder (Release Writer's to the Summarizer),
// chats lose the agent, the agents are deleted, and it happens once.
func TestReworkAgentsOnce(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, err := s.EnsureBuiltinAgent(ctx, builtinCoder()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnsureBuiltinAgent(ctx, Agent{Name: "Summarizer", Builtin: BuiltinSummarizer, Model: "claude-haiku-5-5", Effort: "medium", MaxTokens: 16000}); err != nil {
		t.Fatal(err)
	}
	coder, _ := s.BuiltinAgent(ctx, BuiltinCoder)
	sum, _ := s.BuiltinAgent(ctx, BuiltinSummarizer)
	mk := func(name string) int64 {
		id, err := s.CreateAgent(ctx, Agent{Name: name, Model: "claude-opus-5-5", Effort: "medium", MaxTokens: 4000})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	impl, rel, res := mk("Implementer"), mk("Release Writer"), mk("Merge Resolver")
	pid, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "W"}, []Step{
		{Name: "A", AgentID: impl, PromptTemplate: "a"},
		{Name: "B", AgentID: rel, PromptTemplate: "b"},
		{Name: "C", AgentID: res, PromptTemplate: "{{.Input}}"},
		{Name: "D", AgentID: coder.ID, PromptTemplate: "d"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cid, err := s.CreateChatAs(ctx, pid, ChatSpeaker{Model: "claude-opus-5-5", AgentID: impl})
	if err != nil {
		t.Fatal(err)
	}
	rw := AgentRework{Coder: coder.ID, Summarizer: sum.ID, ToSummarizer: []string{"Release Writer"}}
	n, err := s.ReworkAgentsOnce(ctx, "rework", rw)
	if err != nil || n != 3 {
		t.Fatalf("rework = %d, %v", n, err)
	}
	steps, _ := s.ListSteps(ctx, wid)
	want := []struct {
		agent int64
		tmpl  string
	}{{coder.ID, "a"}, {sum.ID, "b"}, {coder.ID, "{{.Input}}"}, {coder.ID, "d"}}
	for i, st := range steps {
		if st.AgentID != want[i].agent || st.PromptTemplate != want[i].tmpl {
			t.Errorf("step %s = agent %d %q, want %d %q", st.Name, st.AgentID, st.PromptTemplate, want[i].agent, want[i].tmpl)
		}
	}
	if list, _ := s.ListAgents(ctx); len(list) != 2 {
		t.Fatalf("agents left: %+v", list)
	}
	if c, err := s.GetChat(ctx, cid); err != nil || c.AgentID != 0 {
		t.Fatalf("chat = %+v, %v", c, err)
	}
	// Agents created afterwards are kept.
	mk("Mine")
	if n, err := s.ReworkAgentsOnce(ctx, "rework", rw); err != nil || n != 0 {
		t.Fatalf("second rework = %d, %v", n, err)
	}
	if list, _ := s.ListAgents(ctx); len(list) != 3 {
		t.Fatalf("custom agent removed: %+v", list)
	}
}

// TestPlanChatsHidden: conversations of the removed Plan tab (issue #119)
// are kept but cannot be opened, listed or continued as chats.
func TestPlanChatsHidden(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	res, err := s.db.W.ExecContext(ctx, `INSERT INTO chats (project_id, model, kind, created_at, updated_at) VALUES (?, 'claude-opus-5-5', 'plan', ?, ?)`, pid, s.now(), s.now())
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	if _, err := s.GetChat(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	if _, err := s.LatestChat(ctx); !errors.Is(err, ErrNotFound) {
		t.Errorf("latest: %v", err)
	}
	if _, _, err := s.AddChatTurnAs(ctx, id, pid, ChatSpeaker{Model: "claude-opus-5-5"}, "hi"); !errors.Is(err, ErrNotFound) {
		t.Errorf("add turn: %v", err)
	}
	if err := s.UpdateChat(ctx, id, pid, "claude-opus-5-5"); !errors.Is(err, ErrNotFound) {
		t.Errorf("update: %v", err)
	}
	if list, _ := s.ListChats(ctx, 10); len(list) != 0 {
		t.Errorf("listed: %+v", list)
	}
}

// TestBuiltinProfileSteps checks issue #122's agent-less steps: a step
// naming a built-in profile is stored without an agent, shown with the
// profile's name and model, snapshotted into runs with the profile's model
// and prompt, and kept by a clone; internal workflows are left out of
// workflow lists.
func TestBuiltinProfileSteps(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	pid, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	wid, err := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Update docs", GlobalKey: GlobalDocs}, []Step{
		{Name: "Write docs", Builtin: "docs", PromptTemplate: "{{.Input}}", RepoAccess: RepoWrite},
		{Name: "Commit", Kind: StepCommit, Builtin: "docs"},
	})
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := s.ListSteps(ctx, wid)
	if steps[0].AgentID != 0 || steps[0].Builtin != "docs" || steps[0].AgentName == "" || steps[0].AgentModel != "claude-sonnet-5-5" || steps[1].Builtin != "" {
		t.Fatalf("steps: %+v", steps)
	}
	runID, err := s.CreateRunWithVars(ctx, wid, "docs", "go", nil)
	if err != nil {
		t.Fatal(err)
	}
	rs, _ := s.ListRunSteps(ctx, runID)
	if rs[0].Model != "claude-sonnet-5-5" || rs[0].MaxTokens == 0 || !strings.Contains(rs[0].SystemPrompt, "technical writer") || rs[0].AgentName != steps[0].AgentName {
		t.Fatalf("snapshot: %+v", rs[0])
	}
	if wfs, _ := s.ListWorkflows(ctx, pid); len(wfs) != 0 {
		t.Fatalf("internal workflow listed: %+v", wfs)
	}
	if w, err := s.GlobalWorkflow(ctx, pid, GlobalDocs); err != nil || w.ID != wid || !w.IsInternal() {
		t.Fatalf("lookup: %+v %v", w, err)
	}
	cid, err := s.CloneWorkflow(ctx, wid)
	if err != nil {
		t.Fatal(err)
	}
	if cs, _ := s.ListSteps(ctx, cid); cs[0].Builtin != "docs" {
		t.Fatalf("clone lost the profile: %+v", cs[0])
	}
	// An unknown profile is not stored.
	bad, _ := s.CreateWorkflow(ctx, Workflow{ProjectID: pid, Name: "Bad"}, []Step{{Name: "X", Builtin: "nope", PromptTemplate: "x"}})
	if bs, _ := s.ListSteps(ctx, bad); bs[0].Builtin != "" {
		t.Fatalf("unknown profile stored: %+v", bs[0])
	}
}
