package web

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/download"
	"copperforge/internal/llm"
	"copperforge/internal/profile"
	"copperforge/internal/repotools"
	"copperforge/internal/store"
)

func hasTool(req llm.Request, name string) bool {
	for _, t := range req.Tools {
		if t.Name == name {
			return true
		}
	}
	return false
}

func TestMayDownload(t *testing.T) {
	build, _ := profile.Lookup(profile.Build)
	docs, _ := profile.Lookup(profile.Docs)
	for _, c := range []struct {
		agent, access string
		want          bool
	}{{"Coder", store.RepoWrite, true}, {build.Name, store.RepoWrite, true}, {"Coder", store.RepoRead, false},
		{"Coder", "", false}, {"Summarizer", store.RepoWrite, false}, {docs.Name, store.RepoWrite, false}, {"Mine", store.RepoWrite, false}} {
		if got := mayDownload(store.RunStep{AgentName: c.agent, RepoAccess: c.access}); got != c.want {
			t.Errorf("%s/%s: %v", c.agent, c.access, got)
		}
	}
}

// TestDownloads runs the Coder with the switch off and on: the tool is only
// there when it is on, binary files reach the commit unchanged and never
// the model, and every attempt is logged (issue #154).
func TestDownloads(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	rec := a.post("/projects", url.Values{"name": {"Shop"}, "default_branch": {"main"}})
	loc := rec.Header().Get("Location")
	projects, _ := e.store.ListProjects(ctx)
	pid := projects[0].ID
	coder, err := e.store.BuiltinAgent(ctx, store.BuiltinCoder)
	if err != nil {
		t.Fatal(err)
	}
	wid, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Get"}, []store.Step{
		{Name: "Code", AgentID: coder.ID, PromptTemplate: "go", RepoAccess: store.RepoWrite},
		{Name: "Commit", Kind: store.StepCommit, PromptTemplate: "feat: logo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	body := "\x89PNG\x00\xff\xfe\r\n"
	e.srv.fetchFile = func(_ context.Context, u string) (download.File, error) {
		if strings.Contains(u, "lan") {
			return download.File{}, download.ErrBlocked
		}
		return download.File{URL: u, Type: "image/png", Data: []byte(body)}, nil
	}
	var offered bool
	var results []llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		offered, results = hasTool(req, downloadTool), nil
		for _, c := range []llm.ToolCall{
			{Name: downloadTool, Input: json.RawMessage(`{"url":"https://example.com/logo.png?v=1","path":"img/logo.png"}`)},
			{Name: downloadTool, Input: json.RawMessage(`{"url":"https://lan.example.com/","path":"x"}`)},
			{Name: downloadTool, Input: json.RawMessage(`{"url":"https://example.com/a","path":"../x"}`)},
			{Name: repotools.ReadFile, Input: json.RawMessage(`{"path":"img/logo.png"}`)},
			{Name: repotools.SearchFiles, Input: json.RawMessage(`{"pattern":"PNG"}`)},
		} {
			results = append(results, req.RunTool(ctx, c))
		}
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	run := func() int64 {
		id, err := e.store.CreateRun(ctx, wid, "manual", "x")
		if err != nil {
			t.Fatal(err)
		}
		e.srv.engine.Notify()
		e.waitRun(id, store.RunSucceeded)
		return id
	}
	run()
	if offered || !results[0].IsError {
		t.Fatalf("switch off: offered=%v %+v", offered, results[0])
	}

	if rec := a.post(loc, url.Values{"name": {"Shop"}, "default_branch": {"main"}, "agent_downloads": {"on"}}); rec.Code != 303 {
		t.Fatalf("save: %d", rec.Code)
	}
	if !strings.Contains(a.get(loc+"/edit").Body.String(), `name="agent_downloads" checked`) {
		t.Fatal("the switch does not show as on")
	}
	id := run()
	if !offered || results[0].IsError || !strings.Contains(results[0].Content, "SHA-256") || strings.Contains(results[0].Content, body) {
		t.Fatalf("download: offered=%v %+v", offered, results[0])
	}
	for i := 1; i < 4; i++ {
		if !results[i].IsError {
			t.Errorf("call %d succeeded: %+v", i, results[i])
		}
	}
	if strings.Contains(results[4].Content, "logo.png") {
		t.Errorf("search read the binary file: %q", results[4].Content)
	}
	r := e.waitGit(id) // the branch is saved after the run has finished
	got, err := e.srv.repos.Manager().ReadFile(pid, r.GitBranch, "img/logo.png")
	if err != nil || string(got) != body {
		t.Fatalf("committed file = %q, %v", got, err)
	}
	page := a.get("/runs/" + itoa(id)).Body.String()
	if !strings.Contains(page, "Binary file, 9 bytes") {
		t.Error("the run page does not mark the file as binary")
	}
	events, err := e.store.ListEvents(ctx, store.EventFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for _, ev := range events {
		log.WriteString(ev.Message + "\n")
	}
	for _, want := range []string{"https://example.com/logo.png?v=1 saved as img/logo.png (9 bytes", "https://lan.example.com/ failed: " + download.ErrBlocked.Error(), "turned on"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("events lack %q:\n%s", want, log.String())
		}
	}
}
