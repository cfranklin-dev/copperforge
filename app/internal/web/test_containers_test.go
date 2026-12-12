package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// testStubs are stand-ins for docker, nsenter and iptables on a test node:
// the "container" is the directory ct, commands run there with sh, and
// iptables keeps its rules in ct/rules (failing while ct/iptables-fail
// exists). Every call is logged to ct/log.
func testStubs(ct string) map[string]string {
	return map[string]string{
		"docker": `#!/bin/sh
CT=` + ct + `
echo "docker $*" >> "$CT/log"
case "$1" in
info|pull) exit 0 ;;
ps) [ -f "$CT/running" ] && echo abc123; exit 0 ;;
rm) rm -f "$CT/running"; exit 0 ;;
network) [ "$2" = inspect ] && exit 1; exit 0 ;;
run) mkdir -p "$CT/fs/workspace"; touch "$CT/running"; echo abc123; exit 0 ;;
cp) dst=${3#*:}
  if [ "$dst" = /workspace ]; then cp -R "$2" "$CT/fs/workspace/"; else cp "$2" "$CT/fs/command.sh"; fi
  exit 0 ;;
exec) shift
  if [ "$1" = -i ]; then echo "deleted list:" >> "$CT/log"; cat >> "$CT/log"; exit 0; fi
  if [ "$1" = -w ]; then cd "$CT/fs/workspace" && exec sh "$CT/fs/command.sh"; fi
  exit 0 ;;
esac
exit 0
`,
		"nsenter": `#!/bin/sh
shift 6
exec "$@"
`,
		"iptables": `#!/bin/sh
CT=` + ct + `
[ -f "$CT/iptables-fail" ] && exit 1
touch "$CT/rules"
op=$1; shift
rule="$*"
case "$op" in
-C) grep -qxF -- "$rule" "$CT/rules" ;;
-I) { echo "$rule"; cat "$CT/rules"; } > "$CT/rules.new"; mv "$CT/rules.new" "$CT/rules" ;;
-D) grep -qxF -- "$rule" "$CT/rules" || exit 1
  grep -vxF -- "$rule" "$CT/rules" > "$CT/rules.new" || true; mv "$CT/rules.new" "$CT/rules" ;;
esac
`,
	}
}

// TestTestContainersEndToEnd covers issue #165 through the real hub,
// archive endpoint and agent: a project that allows test containers gives
// agent steps with dev node tools test_container_run; the command runs in
// a container (stubbed) with the step's view of the repository copied in
// (pending writes in, pending deletes out) on a network isolated before
// the container starts; the command never reaches a shell on the node as
// an argument; the step's end removes the container, network rules and
// files; and the script refuses to start a container it cannot isolate.
func TestTestContainersEndToEnd(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-901", "Dockerfile", "FROM golang:1.27 AS build\nRUN go build\nFROM gcr.io/distroless/static\nCOPY --from=build /app /app\n")
	commitToMain(t, e, pid, "agentflow/run-902", "keep.txt", "kept\n")
	commitToMain(t, e, pid, "agentflow/run-903", "gone.txt", "old\n")
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	ct := t.TempDir()
	node, home := e2eNodeWith(t, e, a, store.NodeDev, testStubs(ct))
	if err := os.WriteFile(filepath.Join(home, "docker.pid"), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setTemplate(t, e, pid, compose.Template{Services: []compose.Service{{Name: "web", Source: compose.SourceBuild, Context: ".",
		Ports: []compose.Port{{Container: 8080, Public: true, Prod: 18990, Primary: true}}}}})
	if rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"},
		"dev_node": {itoa(node)}, "block_on": {"medium"}, "test_containers": {"on"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body)
	}
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	if !cfg.TestContainers {
		t.Fatal("the opt-in was not saved")
	}
	if !deploy.NodeKind(cfg.Kind) {
		cfg.Kind = store.DeployCompose
		if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}

	aid, _ := e.store.CreateAgent(ctx, store.Agent{Name: "Dev", Model: "claude-opus-5-5", MaxTokens: 4000})
	wf, err := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "Fix"}, []store.Step{
		{Name: "Fix", AgentID: aid, PromptTemplate: "{{.Input}}", RepoAccess: store.RepoWrite, NodeTools: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := e.store.CreateRun(ctx, wf, "manual", "x")
	run, _ := e.store.GetRun(ctx, runID)
	steps, _ := e.store.ListRunSteps(ctx, runID)
	st := steps[0]
	_ = e.store.AddRunChange(ctx, runID, st.ID, "new.txt", "hello from the run\n", false)
	_ = e.store.AddRunChange(ctx, runID, st.ID, "gone.txt", "", true)

	sess := devNodes{e.srv}.Open(ctx, run, st).(*devNodeSession)
	var tool *llm.Tool
	for _, tl := range sess.Tools() {
		if tl.Name == testContainerTool {
			tool = &tl
		}
	}
	if tool == nil {
		t.Fatalf("no test container tool: %s", sess.Instructions())
	}
	if images := tool.Properties["image"].(map[string]any)["enum"].([]string); strings.Join(images, ",") != "golang:1.27,gcr.io/distroless/static" {
		t.Fatalf("images %v", images)
	}

	cmd := `cat new.txt keep.txt; ls; echo "$(echo nested)"; exit 3`
	in, _ := json.Marshal(map[string]any{"command": cmd})
	r := sess.Run(ctx, llm.ToolCall{Name: testContainerTool, Input: in})
	if r.IsError || !strings.Contains(r.Content, "Exit status: 3") || !strings.Contains(r.Content, "hello from the run") ||
		!strings.Contains(r.Content, "kept") || !strings.Contains(r.Content, "nested") || strings.Contains(r.Content, "gone.txt") ||
		!strings.Contains(r.Content, "<test_container_output>") {
		t.Fatalf("result: %+v", r)
	}
	log, _ := os.ReadFile(filepath.Join(ct, "log"))
	_, name, br := deploy.TestNames(runID, st.ID)
	for _, want := range []string{"docker network create --label copperforge.test=1 -o com.docker.network.bridge.name=" + br + " " + name,
		"--network " + name, "--entrypoint sleep golang:1.27", "deleted list:\ngone.txt"} {
		if !strings.Contains(string(log), want) {
			t.Fatalf("docker log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(string(log), " -v ") || strings.Contains(string(log), "--mount") || strings.Contains(string(log), "nested") {
		t.Fatalf("a mount or the command reached docker's arguments:\n%s", log)
	}
	rules, _ := os.ReadFile(filepath.Join(ct, "rules"))
	if n := strings.Count(string(rules), "DOCKER-USER -i "+br+" -d "); n < len(deploy.TestBlockedNets) ||
		strings.Count(string(rules), "-j REJECT") != len(deploy.TestBlockedNets) {
		t.Fatalf("%d rules:\n%s", n, rules)
	}
	// DNS to the namespace's resolver (here this machine's resolv.conf)
	// goes above the rejects.
	if strings.Contains(string(rules), "--dport 53 -j ACCEPT") && !strings.Contains(strings.SplitN(string(rules), "\n", 2)[0], "--dport 53 -j ACCEPT") {
		t.Fatalf("DNS rule below the rejects:\n%s", rules)
	}
	firstRules := string(rules)
	dir, _, _ := deploy.TestNames(runID, st.ID)
	if _, err := os.Stat(filepath.Join(home, "apps", dir, "workspace", "new.txt")); err != nil {
		t.Fatalf("test files not unpacked: %v", err)
	}

	// A second command reuses the container and keeps the rules single.
	in, _ = json.Marshal(map[string]any{"command": "true", "image": "golang:1.27"})
	if r := sess.Run(ctx, llm.ToolCall{Name: testContainerTool, Input: in}); r.IsError || !strings.Contains(r.Content, "Exit status: 0") {
		t.Fatalf("second: %+v", r)
	}
	log, _ = os.ReadFile(filepath.Join(ct, "log"))
	rules, _ = os.ReadFile(filepath.Join(ct, "rules"))
	if strings.Count(string(log), "docker run ") != 1 || string(rules) != firstRules {
		t.Fatalf("container or rules duplicated:\n%s\n%s", log, rules)
	}
	in, _ = json.Marshal(map[string]any{"command": "true", "image": "alpine:3"})
	if r := sess.Run(ctx, llm.ToolCall{Name: testContainerTool, Input: in}); !r.IsError || !strings.Contains(r.Content, "image must be one of") {
		t.Fatalf("other image: %+v", r)
	}

	// The step's end removes everything.
	sess.Close()
	rules, _ = os.ReadFile(filepath.Join(ct, "rules"))
	log, _ = os.ReadFile(filepath.Join(ct, "log"))
	if strings.TrimSpace(string(rules)) != "" || !strings.Contains(string(log), "docker rm -f "+name) || !strings.Contains(string(log), "docker network rm "+name) {
		t.Fatalf("not cleaned up:\n%s\n%s", rules, log)
	}
	if _, err := os.Stat(filepath.Join(home, "apps", dir)); !os.IsNotExist(err) {
		t.Fatalf("test directory left: %v", err)
	}

	// No isolation, no container.
	if err := os.WriteFile(filepath.Join(ct, "iptables-fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(ct, "log"))
	sess = devNodes{e.srv}.Open(ctx, run, st).(*devNodeSession)
	r = sess.Run(ctx, llm.ToolCall{Name: testContainerTool, Input: json.RawMessage(`{"command":"echo should-not-run"}`)})
	log, _ = os.ReadFile(filepath.Join(ct, "log"))
	if !r.IsError || !strings.Contains(r.Content, "Could not keep the test network away from private addresses") ||
		strings.Contains(string(log), "docker run ") || strings.Contains(r.Content, "should-not-run") {
		t.Fatalf("not fail-closed: %+v\n%s", r, log)
	}
	sess.Close()

	// Through the engine: the step's end removes its container.
	_ = os.Remove(filepath.Join(ct, "iptables-fail"))
	_ = os.Remove(filepath.Join(ct, "log"))
	var got llm.ToolResult
	e.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		got = req.RunTool(ctx, llm.ToolCall{Name: testContainerTool, Input: json.RawMessage(`{"command":"cat new.txt"}`)})
		return llm.Result{Text: "done", StopReason: "end_turn"}, nil
	}
	e.startEngine()
	run2, _ := e.store.CreateRun(ctx, wf, "manual", "y")
	e.srv.engine.Notify()
	e.waitRun(run2, store.RunSucceeded)
	steps2, _ := e.store.ListRunSteps(ctx, run2)
	_, name2, _ := deploy.TestNames(run2, steps2[0].ID)
	log, _ = os.ReadFile(filepath.Join(ct, "log"))
	if got.IsError || !strings.Contains(got.Content, "Exit status: 0") || !strings.Contains(string(log), "docker run -d --rm --name "+name2) ||
		!strings.Contains(string(log), "docker network rm "+name2) {
		t.Fatalf("engine run: %+v\n%s", got, log)
	}
}

// Test containers are off by default: dev node tools alone do not offer
// them; deploy directories may not take a test directory's name.
func TestTestContainersOptIn(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	dev, _ := approvedNode(t, e, "dev-1", store.NodeDev)
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	cfg.DevNodeID = dev
	if err := e.store.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	sess := devNodes{e.srv}.Open(ctx, store.Run{ID: 1, ProjectID: pid}, store.RunStep{ID: 1}).(*devNodeSession)
	if sess.reason != "" || sess.tests != nil || sess.IsTool(testContainerTool) || strings.Contains(sess.Instructions(), testContainerTool) {
		t.Fatalf("test containers offered without the opt-in: %q %v", sess.reason, sess.tests)
	}
	for _, tl := range sess.Tools() {
		if tl.Name == testContainerTool {
			t.Fatal("tool offered")
		}
	}
	if r := sess.Run(ctx, llm.ToolCall{Name: testContainerTool, Input: json.RawMessage(`{"command":"id"}`)}); !r.IsError {
		t.Fatalf("ran without the opt-in: %+v", r)
	}

	// Allowed, but the template names no usable image: unavailable, and the prompt says why.
	cfg.TestContainers = true
	_ = e.store.SaveDeployConfig(ctx, cfg)
	setTemplate(t, e, pid, compose.Template{Services: []compose.Service{{Name: "web", Source: compose.SourceBuild, Context: ".",
		Ports: []compose.Port{{Container: 80, Public: true, Prod: 18991, Primary: true}}}}})
	sess = devNodes{e.srv}.Open(ctx, store.Run{ID: 1, ProjectID: pid}, store.RunStep{ID: 1}).(*devNodeSession)
	if sess.tests != nil || !strings.Contains(sess.Instructions(), "Test containers are allowed for this project but unavailable") {
		t.Fatalf("unavailable note missing:\n%s", sess.Instructions())
	}

	rec := a.post("/projects/"+itoa(pid)+"/deploy", url.Values{"enabled": {"on"}, "prod_branch": {"prod"}, "prod_node": {itoa(cfg.ProdNodeID)},
		"deploy_dir": {"cftest.r1.s1"}, "block_on": {"medium"}})
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "kept for test containers") {
		t.Fatalf("reserved dir accepted: %d", rec.Code)
	}
	if got := store.AppDirName("cftest.r1.s1", "Shop"); got != "shop" {
		t.Fatalf("AppDirName = %q", got)
	}
}
