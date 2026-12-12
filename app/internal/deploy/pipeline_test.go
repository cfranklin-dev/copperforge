package deploy

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"copperforge/internal/compose"
	"copperforge/internal/db"
	"copperforge/internal/engine"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/llm/llmtest"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

var testCommit = strings.Repeat("ab", 20)

type fakeRepos struct {
	reads atomic.Int32
	extra map[string]string // more files in every commit
}

func (f *fakeRepos) Tarball(_ context.Context, _ int64, commit string) ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte("services: {}\n")
	_ = tw.WriteHeader(&tar.Header{Name: "compose.yaml", Mode: 0o644, Size: int64(len(body))})
	_, _ = tw.Write(body)
	for name, b := range f.extra {
		_ = tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b))})
		_, _ = tw.Write([]byte(b))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes(), nil
}

func (f *fakeRepos) ReadTree(_ context.Context, _ int64, commit string, _, _ int) (gitrepo.TreeFiles, error) {
	f.reads.Add(1)
	return gitrepo.TreeFiles{Commit: commit, Files: []gitrepo.TreeFile{{Path: "main.go", Content: "package main"}, {Path: "logo.png", Size: 9, Skipped: "binary"}}, Total: 12}, nil
}

// fakeNode is a node behind a fake NodeRunner: it records the app execs,
// unpacks offered releases and keeps the release marker.
type fakeNode struct {
	mu        sync.Mutex
	node      store.Node
	offline   bool
	execs     []nodeproto.AppExec
	files     map[string]string
	offered   map[int64][]byte
	release   string
	failMatch string // a script containing this exits 1 after printing "boom"
	execErr   error  // every exec fails to reach the node
	badMarker bool
	firewalls int
	exits     map[string]int    // a script containing the key exits with the value (no output)
	say       map[string]string // a script containing the key also prints the value
	events    []string          // exec IDs and "firewall", in order
}

func (f *fakeNode) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.execs) }

func (f *fakeNode) Node(context.Context, int64) (store.Node, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.node, !f.offline, nil
}

func (f *fakeNode) Firewall(context.Context, int64, io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.firewalls++
	f.events = append(f.events, "firewall")
	return nil
}

func (f *fakeNode) OfferRelease(dep, _ int64, data []byte) (nodeproto.Release, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offered == nil {
		f.offered = map[int64][]byte{}
	}
	f.offered[dep] = data
	sum := sha256.Sum256(data)
	return nodeproto.Release{DeploymentID: dep, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}, func() {
		f.mu.Lock()
		delete(f.offered, dep)
		f.mu.Unlock()
	}
}

func (f *fakeNode) Exec(_ context.Context, _ int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := req.Validate(); err != nil {
		return nodeproto.AppExecDone{}, err
	}
	if f.execErr != nil {
		return nodeproto.AppExecDone{}, f.execErr
	}
	f.execs = append(f.execs, req)
	f.events = append(f.events, req.ID)
	for match, code := range f.exits {
		if strings.Contains(req.Script, match) {
			return nodeproto.AppExecDone{ID: req.ID, Exit: code}, nil
		}
	}
	if req.Release != nil {
		gz, err := gzip.NewReader(bytes.NewReader(f.offered[req.Release.DeploymentID]))
		if err != nil {
			return nodeproto.AppExecDone{}, err
		}
		tr := tar.NewReader(gz)
		f.files = map[string]string{}
		for {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(tr)
			f.files[hdr.Name] = string(b)
		}
		f.release = testCommit
		if f.badMarker {
			f.release = "old"
		}
	}
	if strings.HasPrefix(req.Script, "cat ") {
		_, _ = io.WriteString(out, f.release+"\n")
		return nodeproto.AppExecDone{ID: req.ID, Output: f.release + "\n"}, nil
	}
	first, _, _ := strings.Cut(req.Script, "\n")
	_, _ = io.WriteString(out, "running: "+first+"\n")
	for match, text := range f.say {
		if strings.Contains(req.Script, match) {
			_, _ = io.WriteString(out, text)
		}
	}
	if f.failMatch != "" && strings.Contains(req.Script, f.failMatch) {
		_, _ = io.WriteString(out, "boom\n")
		return nodeproto.AppExecDone{ID: req.ID, Exit: 1}, nil
	}
	return nodeproto.AppExecDone{ID: req.ID}, nil
}

type harness struct {
	st     *store.Store
	p      *Pipeline
	node   *fakeNode
	repos  *fakeRepos
	llm    *llmtest.Fake
	pid    int64
	nodeID int64
	health *atomic.Int32 // health check status code
}

func newPipeline(t *testing.T, reply string) *harness {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := store.New(d)
	pid, _ := st.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main", Context: "ctx"})
	_ = st.SetSetting(ctx, store.SettingDeployments, "true")
	n, _ := st.CreateNode(ctx, store.NodeSettings{Name: "prod-1", Role: store.NodeProd, Docker: true, Firewall: true}, "tok")
	_, _ = st.EnrollNode(ctx, store.Enrollment{Token: "tok", PublicKey: "K", Hostname: "prod-1", IP: "10.0.0.20", Arch: "amd64"})
	_ = st.ApproveNode(ctx, n.ID, "K")
	node, _ := st.GetNode(ctx, n.ID)
	health := &atomic.Int32{}
	health.Store(200)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(int(health.Load())) }))
	t.Cleanup(hs.Close)
	cfg, _ := st.GetDeployConfig(ctx, pid)
	if cfg.StaticPort != 80 || cfg.Target != store.TargetNode || cfg.Kind != store.DeployStaticDocker {
		t.Fatalf("defaults: %+v", cfg)
	}
	cfg.Enabled, cfg.ProdNodeID, cfg.HealthURL, cfg.StaticPort = true, n.ID, hs.URL+"/healthz", 8081
	if err := st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	h := &harness{st: st, node: &fakeNode{node: node}, repos: &fakeRepos{}, pid: pid, nodeID: n.ID, health: health}
	h.llm = &llmtest.Fake{Respond: func(context.Context, llm.Request) (llm.Result, error) {
		return llm.Result{StopReason: "end_turn", Text: reply, ServedModel: ReviewModel, InputTokens: 1000, OutputTokens: 50}, nil
	}}
	h.p = &Pipeline{
		Store: st, Repos: h.repos, LLM: h.llm,
		Model: func(context.Context) llm.Model { return llm.Model{ID: ReviewModel, DisplayName: "Claude Fable 5.2"} },
		Nodes: h.node,
		HTTP:  hs.Client(), Broker: engine.NewBroker(), Log: slog.New(slog.DiscardHandler),
		VerifyWait: 50 * time.Millisecond, Poll: time.Millisecond,
	}
	return h
}

func (h *harness) deploy(t *testing.T, trigger string) store.Deployment {
	t.Helper()
	return h.deployEnv(t, trigger, store.EnvProd)
}

func (h *harness) deployEnv(t *testing.T, trigger, env string) store.Deployment {
	t.Helper()
	ctx := context.Background()
	id, err := h.st.CreateDeployment(ctx, store.Deployment{ProjectID: h.pid, Commit: testCommit, Branch: "prod", Trigger: trigger, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	h.p.Run(ctx, id)
	d, err := h.st.GetDeployment(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

const cleanReview = `{"summary":"Sound.","findings":[{"severity":"low","title":"Hardening","location":"main.go","detail":"d"}]}`
const badReview = `{"summary":"Bad.","findings":[{"severity":"high","title":"SQL injection","location":"db.go:3","detail":"d"}]}`

// TestPipelineDeploys covers a successful node deployment: review recorded
// with usage, the firewall opened, the release offered and withdrawn, the
// type's fixed script run as an app exec in the app directory with the
// commit and ports in its environment, the release marker read back and
// the health check. A second deployment of the same commit reuses the
// passed review.
func TestPipelineDeploys(t *testing.T) {
	h := newPipeline(t, cleanReview)
	d := h.deploy(t, store.TriggerPromote)
	if d.Status != store.DeploySucceeded || d.Error != "" || d.ReviewStatus != store.ReviewPassed || len(d.ReviewFindings) != 1 ||
		d.Input != 1000 || d.Model != ReviewModel || d.Host != "prod-1" || !strings.HasPrefix(d.ReviewSummary, "Coverage: 1 of 2 files were not read") {
		t.Fatalf("deployment: %+v", d)
	}
	f := h.node
	if len(f.execs) != 2 || f.firewalls != 1 || len(f.offered) != 0 || f.files["compose.yaml"] == "" {
		t.Fatalf("node: execs=%d firewalls=%d offered=%d files=%v", len(f.execs), f.firewalls, len(f.offered), f.files)
	}
	run := f.execs[0]
	if run.Script != NodeComposeCommand || run.Dir != "shop" || run.Release == nil ||
		!strings.Contains(strings.Join(run.Env, " "), "COPPERFORGE_COMMIT="+testCommit+" COPPERFORGE_ENV=prod COPPERFORGE_PORTS=8081/tcp COPPERFORGE_BRANCH=prod") {
		t.Fatalf("deploy exec: %+v", run)
	}
	// The environment's addresses reach the containers (issue #169).
	if e := strings.Join(run.Env, " "); !strings.Contains(e, "COPPERFORGE_PUBLIC_URL=http://10.0.0.20:8081") || !strings.Contains(e, "COPPERFORGE_HOSTNAMES=10.0.0.20:8081") {
		t.Fatalf("address env: %q", run.Env)
	}
	if prod := f.files[".copperforge/compose.prod.yaml"]; !strings.Contains(prod, `"COPPERFORGE_PUBLIC_URL": "${COPPERFORGE_PUBLIC_URL:-}"`) || !strings.Contains(prod, `"COPPERFORGE_ENV": "prod"`) {
		t.Fatalf("prod override lacks the built-in variables:\n%s", prod)
	}
	// The commit has no compiled files: the release carries the template's
	// (the static site the old type converts to).
	if !strings.Contains(f.files[".copperforge/compose.prod.yaml"], `"8081:80/tcp"`) || !strings.Contains(f.files[".copperforge/compose.yaml"], "nginx:1.28-alpine") {
		t.Fatalf("compose files: %v", f.files)
	}
	if v := f.execs[1]; v.Script != "cat "+ReleaseFile || !v.Capture || v.Release != nil {
		t.Fatalf("verify exec: %+v", v)
	}
	for _, want := range []string{"Security review with Claude Fable 5.2", "Review: 1 low", "Opening the public ports (8081/tcp)", "the release carries the files compiled from the current template", "prod node prod-1 (~/apps/shop)", "Release marker matches", "answered OK"} {
		if !strings.Contains(d.Log, want) {
			t.Errorf("log lacks %q:\n%s", want, d.Log)
		}
	}
	req := h.llm.Calls()[0]
	if !strings.Contains(req.Prompt, "package main") || !strings.Contains(req.System, "ctx") {
		t.Fatal("review request lacks the repository or the project context")
	}
	d2 := h.deploy(t, store.TriggerManual)
	if d2.Status != store.DeploySucceeded || d2.ReviewStatus != store.ReviewPassed || len(h.llm.Calls()) != 1 || d2.Input != 0 || !strings.Contains(d2.Log, "reusing the review of deployment #1") {
		t.Fatalf("redeploy: %+v (%d calls)", d2, len(h.llm.Calls()))
	}
}

// TestPipelineBlocks covers the blocking policy: a high finding blocks by
// default (nothing reaches the host), "deploy anyway" deploys with the
// findings recorded as ignored, a reused review is judged by the current
// policy, and policy none only records.
func TestPipelineBlocks(t *testing.T) {
	h := newPipeline(t, badReview)
	d := h.deploy(t, store.TriggerPromote)
	if d.Status != store.DeployBlocked || d.ReviewStatus != store.ReviewBlocked || !strings.Contains(d.Error, "1 issue(s) at or above medium") || h.node.count() != 0 {
		t.Fatalf("blocked: %+v execs=%d", d, h.node.count())
	}
	d = h.deploy(t, store.TriggerOverride)
	if d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewIgnored || len(d.ReviewFindings) != 1 || len(h.llm.Calls()) != 1 {
		t.Fatalf("override: %+v", d)
	}

	// A looser policy judges the same review again, without a new call.
	ctx := context.Background()
	setPolicy := func(p string) {
		cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
		cfg.BlockOn = p
		_ = h.st.SaveDeployConfig(ctx, cfg)
	}
	setPolicy(store.BlockCritical)
	if d := h.deploy(t, store.TriggerManual); d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewPassed || h.repos.reads.Load() != 1 || len(h.llm.Calls()) != 1 {
		t.Fatalf("critical policy: %+v", d)
	}
	// Tightening the policy again blocks the same commit: a reused review
	// is never a pass under a stricter policy.
	setPolicy(store.BlockHigh)
	if d := h.deploy(t, store.TriggerManual); d.Status != store.DeployBlocked || len(h.llm.Calls()) != 1 {
		t.Fatalf("tightened policy: %+v", d)
	}
	setPolicy(store.BlockNone)
	if d := h.deploy(t, store.TriggerManual); d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewIgnored {
		t.Fatalf("policy none: %+v", d)
	}
}

// TestPipelineSkipReview: a project set to skip the review deploys without
// reading the repository or calling the model (issue #121).
func TestPipelineSkipReview(t *testing.T) {
	h := newPipeline(t, badReview)
	ctx := context.Background()
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.SkipReview = true
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	d := h.deploy(t, store.TriggerPromote)
	if d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewSkipped || len(h.llm.Calls()) != 0 || h.repos.reads.Load() != 0 {
		t.Fatalf("skip: %+v calls=%d", d, len(h.llm.Calls()))
	}
	if got, _ := h.st.GetDeployConfig(ctx, h.pid); !got.SkipReview {
		t.Fatal("skip_review not stored")
	}
}

// TestPipelineReviewFailsClosed: a failed review blocks whatever the
// policy; only a confirmed override deploys without one.
func TestPipelineReviewFailsClosed(t *testing.T) {
	h := newPipeline(t, "")
	h.llm.Respond = func(context.Context, llm.Request) (llm.Result, error) { return llm.Result{StopReason: "refusal"}, nil }
	d := h.deploy(t, store.TriggerPromote)
	if d.Status != store.DeployBlocked || d.ReviewStatus != store.ReviewFailed || !strings.Contains(d.Error, "could not be completed") || h.node.count() != 0 {
		t.Fatalf("failed review: %+v", d)
	}
	ctx := context.Background()
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.BlockOn = store.BlockNone
	_ = h.st.SaveDeployConfig(ctx, cfg)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployBlocked {
		t.Fatalf("policy none still needs a completed review: %+v", d)
	}
	if d := h.deploy(t, store.TriggerOverride); d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewFailed || !strings.Contains(d.Log, "deploying anyway as confirmed") {
		t.Fatalf("override: %+v", d)
	}
}

// TestPipelineFailures covers a failing script, a wrong release marker, a
// failing health check, an offline node, settings changed since Save, a
// project still on an SSH target, a type nodes cannot run, and the
// switches checked at run time.
func TestPipelineFailures(t *testing.T) {
	ctx := context.Background()
	h := newPipeline(t, cleanReview)
	h.node.failMatch = "docker run"
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "failed (exit 1)") || !strings.Contains(d.Log, "boom") {
		t.Fatalf("script failure: %+v", d)
	}
	h.node.failMatch, h.node.badMarker = "", true
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, `reports release "old"`) {
		t.Fatalf("marker: %+v", d)
	}
	h.node.badMarker = false
	h.health.Store(502)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "health check: status 502") {
		t.Fatalf("health: %+v", d)
	}
	h.health.Store(200)
	h.node.execErr = fmt.Errorf("%w: the node's agent disconnected before it answered", ErrNodeDisconnected)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "it may still finish on the node") {
		t.Fatalf("disconnect: %+v", d)
	}
	h.node.execErr = nil
	h.node.offline = true
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "not connected") {
		t.Fatalf("offline: %+v", d)
	}
	h.node.offline = false
	// The node became a dev node after the settings were saved.
	n, _ := h.st.GetNode(ctx, h.nodeID)
	_ = h.st.UpdateNodeSettings(ctx, h.nodeID, store.NodeSettings{Name: n.Name, Role: store.NodeDev, Docker: true})
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "is a dev node") {
		t.Fatalf("role changed: %+v", d)
	}
	_ = h.st.UpdateNodeSettings(ctx, h.nodeID, store.NodeSettings{Name: n.Name, Role: store.NodeProd, Docker: true})
	h.node.node.Role = store.NodeProd
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	legacy := cfg
	legacy.Target = store.TargetSSH
	_ = h.st.SaveDeployConfig(ctx, legacy)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "pick a prod node") {
		t.Fatalf("legacy target: %+v", d)
	}
	custom := cfg
	custom.Kind = store.DeployCustom
	_ = h.st.SaveDeployConfig(ctx, custom)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "cannot deploy to a node") {
		t.Fatalf("custom type: %+v", d)
	}
	_ = h.st.SaveDeployConfig(ctx, cfg)
	if d := h.deployEnv(t, store.TriggerDev, store.EnvDev); d.Status != store.DeployFailed || !strings.Contains(d.Error, "no dev node") {
		t.Fatalf("no dev node: %+v", d)
	}
	_ = h.st.SetSetting(ctx, store.SettingDeployments, "false")
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "turned off in Settings") {
		t.Fatalf("global off: %+v", d)
	}
	_ = h.st.SetSetting(ctx, store.SettingDeployments, "true")
	cfg.Enabled = false
	_ = h.st.SaveDeployConfig(ctx, cfg)
	if d := h.deploy(t, store.TriggerPromote); d.Status != store.DeployFailed || !strings.Contains(d.Error, "turned off for this project") {
		t.Fatalf("project off: %+v", d)
	}
}

// TestPipelineDev covers dev deployments: one an administrator started is
// not reviewed; one an unattended merge started is.
func TestPipelineDev(t *testing.T) {
	ctx := context.Background()
	h := newPipeline(t, cleanReview)
	dn, _ := h.st.CreateNode(ctx, store.NodeSettings{Name: "dev-1", Role: store.NodeDev, Docker: true}, "tok2")
	_, _ = h.st.EnrollNode(ctx, store.Enrollment{Token: "tok2", PublicKey: "K2", Hostname: "dev-1", Arch: "amd64"})
	_ = h.st.ApproveNode(ctx, dn.ID, "K2")
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.DevNodeID = dn.ID
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	h.node.node, _ = h.st.GetNode(ctx, dn.ID)
	// Production's health check fails; dev deployments do not use it.
	h.health.Store(500)
	d := h.deployEnv(t, store.TriggerDev, store.EnvDev)
	if d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewSkipped || len(h.llm.Calls()) != 0 || d.NodeID != 0 && d.NodeID != dn.ID {
		t.Fatalf("dev deploy: %+v", d)
	}
	if h.node.node.Firewall || h.node.firewalls != 0 {
		t.Fatal("the firewall was changed on a node without one")
	}
	d = h.deployEnv(t, store.TriggerDevMerged, store.EnvDev)
	if d.Status != store.DeploySucceeded || d.ReviewStatus != store.ReviewPassed || len(h.llm.Calls()) != 1 {
		t.Fatalf("unattended dev deploy: %+v", d)
	}
	// With a dev health check URL, dev deployments check it.
	cfg, _ = h.st.GetDeployConfig(ctx, h.pid)
	cfg.DevHealthURL = cfg.HealthURL
	_ = h.st.SaveDeployConfig(ctx, cfg)
	if d := h.deployEnv(t, store.TriggerDev, store.EnvDev); d.Status != store.DeployFailed || !strings.Contains(d.Error, "health check: status 500") {
		t.Fatalf("dev health: %+v", d)
	}
}

func TestValidation(t *testing.T) {
	if ValidHealthURL("https://u:p@x.com/") == nil || ValidHealthURL("ftp://x") == nil || ValidHealthURL("https://x.com/health") != nil { // pragma: allowlist secret
		t.Error("health URL")
	}
	if shQuote("it's") != `'it'\''s'` {
		t.Error("quote")
	}
	if !NodeKind(store.DeployContainer) || NodeKind(store.DeployCustom) || NodeKind(store.DeployStatic) || NodeCommandFor(store.DeployCustom) != "" {
		t.Error("node kinds")
	}
	if strings.Contains(NodeComposeCommand, "conf.d/copperforge") || strings.Contains(NodeComposeCommand, "get.docker.com") || strings.Contains(NodeComposeCommand, "stop_host_nginx") {
		t.Error("the node script needs root")
	}
}

// TestPipelineIgnoresCommittedCompose: compose files in the commit that
// differ from the template (issue #143: a hand edit, a merge, an outside
// push) never reach the node; the release carries the template's.
func TestPipelineIgnoresCommittedCompose(t *testing.T) {
	h := newPipeline(t, cleanReview)
	h.repos.extra = map[string]string{
		compose.BaseFile:                       "services:\n  app:\n    image: x\n    network_mode: host\n    volumes: [\"/home/coppersmith:/h\"]\n",
		compose.Dir + "/compose.override.yaml": "x: y\n",
	}
	d := h.deploy(t, store.TriggerManual)
	if d.Status != store.DeploySucceeded {
		t.Fatalf("deployment: %s %s", d.Status, d.Error)
	}
	f := h.node.files
	if strings.Contains(f[compose.BaseFile], "network_mode") || !strings.Contains(f[compose.BaseFile], "nginx:1.28-alpine") || f[compose.Dir+"/compose.override.yaml"] != "" {
		t.Fatalf("release: %v", f)
	}
	if !strings.Contains(d.Log, "differ from the container template") {
		t.Fatalf("log:\n%s", d.Log)
	}
}

// TestPipelineDeploymentType: a project still on the container type
// deploys with the template it converts to (issue #143): the compose
// script with the app port in the compiled files, whatever custom command
// is saved.
func TestPipelineDeploymentType(t *testing.T) {
	h := newPipeline(t, cleanReview)
	ctx := context.Background()
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.Kind, cfg.AppPort, cfg.DeployCommand = store.DeployContainer, 3000, "echo mine"
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	d := h.deploy(t, store.TriggerManual)
	if d.Status != store.DeploySucceeded {
		t.Fatalf("deployment: %+v", d)
	}
	run := h.node.execs[0]
	if run.Script != NodeComposeCommand || strings.Contains(run.Script, "echo mine") || !strings.Contains(h.node.files[".copperforge/compose.prod.yaml"], `"8081:3000/tcp"`) {
		t.Fatalf("exec %+v\n%v", run, h.node.files)
	}
	if !strings.Contains(d.Log, "Containers: docker compose with the services app") {
		t.Fatalf("log:\n%s", d.Log)
	}
}
