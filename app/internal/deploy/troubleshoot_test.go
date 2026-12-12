package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// TestDiagnosticCommand covers the fixed diagnostics (issue #114): every
// parameter is validated and shell-quoted, paths stay inside the deploy
// directory, and unknown checks or option-looking names are refused.
func TestDiagnosticCommand(t *testing.T) {
	ok := map[string]string{
		`{"check":"release"}`:                                                       "cat '/opt/shop'/.copperforge-release",
		`{"check":"list_files"}`:                                                    "cd '/opt/shop' && ls -la -- '.'",
		`{"check":"list_files","path":"web/static/"}`:                               "cd '/opt/shop' && ls -la -- 'web/static'",
		`{"check":"compose_logs"}`:                                                  "docker compose -p 'cf_shop' logs --no-color --timestamps --tail 200",
		`{"check":"compose_logs","service":"web","lines":5000}`:                     "docker compose -p 'cf_shop' logs --no-color --timestamps --tail 1000 -- 'web'",
		`{"check":"container_logs","service":"copperforge-static-shop","lines":50}`: "docker logs --timestamps --tail 50 -- 'copperforge-static-shop'",
		`{"check":"http_local","port":8080,"path":"/healthz?x=1"}`:                  "curl -sS -m 10 -i -- 'http://127.0.0.1:8080/healthz?x=1'",
		`{"check":"service_logs","unit":"docker.service","lines":20}`:               "journalctl --no-pager -n 20 -u 'docker.service'",
	}
	for in, want := range ok {
		_, cmd, err := DiagnosticCommand("/opt/shop", json.RawMessage(in))
		if err != nil || !strings.Contains(cmd, want) {
			t.Errorf("%s: %q, %v; want %q", in, cmd, err, want)
		}
	}
	for _, in := range []string{
		`{"check":"shell","service":"x"}`,
		`{"check":"list_files","path":"../etc"}`,
		`{"check":"list_files","path":"a/../../etc"}`,
		`{"check":"list_files","path":"-R /"}`,
		`{"check":"list_files","path":"x;rm -rf /"}`,
		`{"check":"container_logs"}`,
		`{"check":"container_logs","service":"--help"}`,
		`{"check":"compose_logs","service":"web;id"}`,
		`{"check":"http_local","port":0}`,
		`{"check":"http_local","port":80,"path":"http://evil"}`,
		`{"check":"http_local","port":80,"path":"/a b"}`,
		`{"check":"service_status","unit":"x y"}`,
		`{"check":"service_status","unit":"-x"}`,
		`not json`,
	} {
		if _, cmd, err := DiagnosticCommand("/opt/shop", json.RawMessage(in)); err == nil {
			t.Errorf("%s accepted: %q", in, cmd)
		}
	}
	tool := DiagnosticTool()
	if tool.Name != "run_diagnostic" || len(tool.Properties["check"].(map[string]any)["enum"].([]string)) != len(Diagnostics) {
		t.Errorf("tool: %+v", tool)
	}
}

func (h *harness) troubleshoot(t *testing.T, deploymentID int64) store.Troubleshoot {
	t.Helper()
	ctx := context.Background()
	id, err := h.st.CreateTroubleshoot(ctx, deploymentID)
	if err != nil {
		t.Fatal(err)
	}
	h.p.Troubleshoot(ctx, id)
	ts, err := h.st.GetTroubleshoot(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// TestTroubleshoot covers a session: the prompt holds the deployment's
// facts and log, the model runs diagnostics on the node as app execs (a
// non-zero exit is output, not a failure; a refused input is an error
// result), output is scrubbed, and the report, diagnostics log and usage
// are stored. With deployments off no tools are offered and nothing runs.
func TestTroubleshoot(t *testing.T) {
	h := newPipeline(t, cleanReview)
	ctx := context.Background()
	h.node.failMatch = "' logs --no-color"
	d := h.deploy(t, store.TriggerManual)
	const secret = "-----BEGIN OPENSSH PRIVATE KEY-----legacy-secret" // pragma: allowlist secret
	_ = h.st.SetDeployKey(ctx, h.pid, secret, "ssh-ed25519 AAAA")     // a stored legacy SSH key is still scrubbed
	sec, _ := h.st.DeploySecrets(ctx, h.pid)
	h.node.mu.Lock()
	h.node.execs = nil
	h.node.mu.Unlock()

	var results []llm.ToolResult
	h.llm.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if len(req.Tools) != 1 || req.RunTool == nil {
			t.Errorf("tools: %+v", req.Tools)
			return llm.Result{StopReason: "end_turn", Text: "no tools"}, nil
		}
		for _, in := range []string{`{"check":"release"}`, `{"check":"compose_logs","service":"web"}`, `{"check":"list_files","path":"../.."}`} {
			results = append(results, req.RunTool(ctx, llm.ToolCall{ID: "t", Name: "run_diagnostic", Input: json.RawMessage(in)}))
		}
		return llm.Result{StopReason: "end_turn", FinalText: "## Summary\nAll good. Key " + sec.PrivateKey, Text: "x",
			ServedModel: TroubleshootModel, InputTokens: 500, CacheReadTokens: 7, OutputTokens: 40}, nil
	}
	ts := h.troubleshoot(t, d.ID)
	if ts.Status != store.TroubleshootSucceeded || ts.Error != "" {
		t.Fatalf("session: %+v", ts)
	}
	if !strings.Contains(ts.Report, "All good") || strings.Contains(ts.Report, sec.PrivateKey) || !strings.Contains(ts.Report, "[secret]") {
		t.Errorf("report not scrubbed: %q", ts.Report)
	}
	if ts.Model != TroubleshootModel || ts.Input != 500 || ts.CacheRead != 7 || ts.Output != 40 {
		t.Errorf("usage: %+v", ts.ModelUsage)
	}
	if len(results) != 3 || results[0].IsError || !strings.Contains(results[0].Content, testCommit) {
		t.Fatalf("release result: %+v", results)
	}
	if results[1].IsError || !strings.Contains(results[1].Content, "boom") || !strings.Contains(results[1].Content, "exit status 1") {
		t.Errorf("non-zero exit should be output: %+v", results[1])
	}
	if !results[2].IsError {
		t.Errorf("escaping path accepted: %+v", results[2])
	}
	for _, want := range []string{"$ release", testCommit, "$ compose_logs web", "boom", "refused:"} {
		if !strings.Contains(ts.Log, want) {
			t.Errorf("log lacks %q:\n%s", want, ts.Log)
		}
	}
	h.node.mu.Lock()
	execs := append([]nodeproto.AppExec(nil), h.node.execs...)
	h.node.mu.Unlock()
	if len(execs) != 2 || !strings.HasPrefix(execs[1].Script, "docker compose -p 'cf_shop' logs") || execs[1].Release != nil {
		t.Errorf("diagnostics run: %+v", execs)
	}
	calls := h.llm.Calls()
	req := calls[len(calls)-1]
	for _, want := range []string{"deployment #", "Status: succeeded", "<deployment_log>", "Deployed " + d.Short(), "run as coppersmith", "available through the run_diagnostic tool on node prod-1"} {
		if !strings.Contains(req.Prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
	if strings.Contains(req.Prompt+req.System, sec.PrivateKey) || !strings.Contains(req.System, "ctx") || req.SystemPrefix == "" {
		t.Errorf("system/prompt: secrets or project context wrong")
	}
	if u, _ := h.st.ProjectDeploymentUsage(ctx, h.pid); len(u) != 2 {
		t.Errorf("usage per model: %+v", u)
	}

	// Deployments off: no tools, no connection, a report from the log alone.
	_ = h.st.SetSetting(ctx, store.SettingDeployments, "false")
	before := h.node.count()
	h.llm.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if len(req.Tools) != 0 || !strings.Contains(req.Prompt, "deployments are turned off") {
			t.Errorf("tools offered with deployments off")
		}
		return llm.Result{StopReason: "end_turn", FinalText: "From the log.", ServedModel: TroubleshootModel}, nil
	}
	if ts := h.troubleshoot(t, d.ID); ts.Status != store.TroubleshootSucceeded || ts.Report != "From the log." || h.node.count() != before {
		t.Errorf("off: %+v execs %d->%d", ts, before, h.node.count())
	}

	// Stop reasons fail the session.
	h.llm.Respond = func(context.Context, llm.Request) (llm.Result, error) {
		return llm.Result{StopReason: "refusal", FinalText: "partial"}, nil
	}
	if ts := h.troubleshoot(t, d.ID); ts.Status != store.TroubleshootFailed || ts.Report != "" || !strings.Contains(ts.Error, "declined") {
		t.Errorf("refusal: %+v", ts)
	}
}

// TestTroubleshootUnreachable: a node whose agent drops becomes an error
// result for the model, which still writes its report; an offline node
// gets no tools at all.
func TestTroubleshootUnreachable(t *testing.T) {
	h := newPipeline(t, cleanReview)
	d := h.deploy(t, store.TriggerManual)
	h.node.execErr = errors.New("the node's agent disconnected")
	var res llm.ToolResult
	h.llm.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		res = req.RunTool(ctx, llm.ToolCall{Name: "run_diagnostic", Input: json.RawMessage(`{"check":"system"}`)})
		return llm.Result{StopReason: "end_turn", FinalText: "Server down."}, nil
	}
	ts := h.troubleshoot(t, d.ID)
	if !res.IsError || !strings.Contains(res.Content, "Cannot reach the node") || ts.Status != store.TroubleshootSucceeded || !strings.Contains(ts.Log, "cannot reach the node") {
		t.Errorf("unreachable: %+v %+v", res, ts)
	}
	h.node.offline = true
	h.llm.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if len(req.Tools) != 0 || !strings.Contains(req.Prompt, "not connected") {
			t.Errorf("tools offered for an offline node")
		}
		return llm.Result{StopReason: "end_turn", FinalText: "Offline."}, nil
	}
	if ts := h.troubleshoot(t, d.ID); ts.Report != "Offline." {
		t.Errorf("offline: %+v", ts)
	}
}
