package deploy

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestDatabasePasswordsScrubbed covers database passwords, which
// Copperforge never stores, scrubbed by shape from what a node prints, for
// a project without any stored secret: the deployment log and the
// troubleshooter's diagnostics (the path dev_node_check shares).
func TestDatabasePasswordsScrubbed(t *testing.T) {
	ctx := context.Background()
	const pw = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
	leak := "app: connecting to postgres://app:" + pw + "@db:5432/app?sslmode=disable (PGPASSWORD=" + pw + ")\n"
	h := dbHarness(t, cleanReview, 18)
	if sec, _ := h.st.DeploySecrets(ctx, h.pid); sec.PrivateKey != "" || sec.APIToken != "" {
		t.Fatal("the project has stored secrets")
	}
	h.node.say = map[string]string{"db_check": leak, "docker logs": leak}
	d := h.deploy(t, store.TriggerManual)
	if d.Status != store.DeploySucceeded || strings.Contains(d.Log, pw) || !strings.Contains(d.Log, "postgres://app:[secret]@db:5432/app") {
		t.Fatalf("deployment log: %s\n%s", d.Status, d.Log)
	}
	var res llm.ToolResult
	h.llm.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.RunTool != nil {
			res = req.RunTool(ctx, llm.ToolCall{ID: "t", Name: "run_diagnostic", Input: json.RawMessage(`{"check":"container_logs","service":"copperforge-shop"}`)})
		}
		return llm.Result{StopReason: "end_turn", FinalText: "Seen.", ServedModel: TroubleshootModel}, nil
	}
	ts := h.troubleshoot(t, d.ID)
	if ts.Status != store.TroubleshootSucceeded || res.IsError || strings.Contains(res.Content, pw) || strings.Contains(ts.Log, pw) ||
		!strings.Contains(res.Content, "PGPASSWORD=[secret]") || !strings.Contains(ts.Log, "postgres://app:[secret]@db") {
		t.Fatalf("diagnostics: %+v\n%s", res, ts.Log)
	}
}

// dbHarness is a pipeline whose project uses the single-container type
// with the managed database (issue #127).
func dbHarness(t *testing.T, reply string, major int) *harness {
	t.Helper()
	h := newPipeline(t, reply)
	ctx := context.Background()
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.Kind, cfg.Database, cfg.DBMajor = store.DeployContainer, true, major
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	return h
}

// eventKinds names the fake node's events by what they did.
func eventKinds(f *fakeNode) string {
	var out []string
	for _, e := range f.events {
		switch {
		case e == "firewall":
			out = append(out, e)
		case strings.Contains(e, "-dbdump-"):
			out = append(out, "dbdump")
		case strings.Contains(e, "-deploy-"):
			out = append(out, "deploy")
		case strings.Contains(e, "-verify-"):
			out = append(out, "verify")
		default:
			out = append(out, e)
		}
	}
	return strings.Join(out, " ")
}

// TestPipelineDatabase covers the managed database in a deployment: a
// prod deployment dumps the database after the review and before
// anything on the node changes (firewall, release, deploy script), the
// version reaches the script as COPPERFORGE_DB_MAJOR, a failed dump fails
// the deployment with nothing else run, no running database skips the
// dump, a blocked review dumps nothing, dev deployments are not dumped,
// a version that is not offered fails before the node is touched, and the
// static type has no database.
func TestPipelineDatabase(t *testing.T) {
	h := dbHarness(t, cleanReview, 18)
	d := h.deploy(t, store.TriggerManual)
	f := h.node
	if d.Status != store.DeploySucceeded || len(h.llm.Calls()) != 1 || eventKinds(f) != "dbdump firewall deploy verify" {
		t.Fatalf("deployment %s %q; events %q", d.Status, d.Error, eventKinds(f))
	}
	dump, run := f.execs[0], f.execs[1]
	if dump.Script != DBBackupScript || strings.Join(dump.Args, " ") != "shop predeploy" || dump.Dir != "" || dump.Release != nil || len(dump.Env) != 0 {
		t.Fatalf("dump exec: %+v", dump)
	}
	if run.Script != NodeComposeCommand || !strings.Contains(strings.Join(run.Env, " "), "COPPERFORGE_DB_MAJOR=18") {
		t.Fatalf("deploy exec: %+v", run)
	}
	for _, want := range []string{"Backing up the production database", "Managed database: PostgreSQL 18 (copperforge_db-shop"} {
		if !strings.Contains(d.Log, want) {
			t.Errorf("log lacks %q:\n%s", want, d.Log)
		}
	}

	// The dump fails: nothing else happens on the node.
	h = dbHarness(t, cleanReview, 18)
	h.node.exits = map[string]int{"invalid backup kind": 1}
	d = h.deploy(t, store.TriggerManual)
	if d.Status != store.DeployFailed || !strings.Contains(d.Error, "database backup before the deployment failed (exit 1)") ||
		!strings.Contains(d.Error, "nothing was deployed") || eventKinds(h.node) != "dbdump" || h.node.offered != nil {
		t.Fatalf("failed dump: %s %q; events %q", d.Status, d.Error, eventKinds(h.node))
	}

	// No database runs yet (exit DBNoDatabase): deployed without a dump.
	h = dbHarness(t, cleanReview, 18)
	h.node.exits = map[string]int{"invalid backup kind": DBNoDatabase}
	d = h.deploy(t, store.TriggerManual)
	if d.Status != store.DeploySucceeded || eventKinds(h.node) != "dbdump firewall deploy verify" || !strings.Contains(d.Log, "No database runs on the node yet") {
		t.Fatalf("no database: %s %q; events %q", d.Status, d.Error, eventKinds(h.node))
	}

	// The review blocks: the database is not touched either.
	h = dbHarness(t, badReview, 18)
	if d = h.deploy(t, store.TriggerManual); d.Status != store.DeployBlocked || len(h.node.events) != 0 {
		t.Fatalf("blocked: %s; events %q", d.Status, eventKinds(h.node))
	}

	// A version that is not offered.
	h = dbHarness(t, cleanReview, 15)
	if d = h.deploy(t, store.TriggerManual); d.Status != store.DeployFailed || !strings.Contains(d.Error, "PostgreSQL 15 is not offered") || len(h.node.events) != 0 || len(h.llm.Calls()) != 0 {
		t.Fatalf("version: %s %q", d.Status, d.Error)
	}

	// Dev: no dump.
	ctx := context.Background()
	h = dbHarness(t, cleanReview, 17)
	dn, _ := h.st.CreateNode(ctx, store.NodeSettings{Name: "dev-1", Role: store.NodeDev, Docker: true}, "tok2")
	_, _ = h.st.EnrollNode(ctx, store.Enrollment{Token: "tok2", PublicKey: "K2", Hostname: "dev-1", Arch: "amd64"})
	_ = h.st.ApproveNode(ctx, dn.ID, "K2")
	cfg, _ := h.st.GetDeployConfig(ctx, h.pid)
	cfg.DevNodeID = dn.ID
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	h.node.node, _ = h.st.GetNode(ctx, dn.ID)
	h.node.exits = map[string]int{"invalid backup kind": 1}
	d = h.deployEnv(t, store.TriggerDev, store.EnvDev)
	if d.Status != store.DeploySucceeded || eventKinds(h.node) != "deploy verify" || !strings.Contains(strings.Join(h.node.execs[0].Env, " "), "COPPERFORGE_DB_MAJOR=17") {
		t.Fatalf("dev: %s %q; events %q", d.Status, d.Error, eventKinds(h.node))
	}

	// The box ticked on the static type: no database at all.
	h = newPipeline(t, cleanReview)
	cfg, _ = h.st.GetDeployConfig(ctx, h.pid)
	cfg.Database, cfg.DBMajor = true, 18
	if err := h.st.SaveDeployConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	d = h.deploy(t, store.TriggerManual)
	if d.Status != store.DeploySucceeded || eventKinds(h.node) != "firewall deploy verify" || strings.Contains(strings.Join(h.node.execs[0].Env, " "), "DB_MAJOR") {
		t.Fatalf("static: %s %q; events %q", d.Status, d.Error, eventKinds(h.node))
	}
}
