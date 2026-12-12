package web

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/logbuf"
	"copperforge/internal/store"
)

// TestDiagnosticsExport checks issue #168: the Settings button downloads a
// .tar.gz with Copperforge's log, events, runs, deployments and each node's
// state and read-only checks, scrubbed of stored secrets.
func TestDiagnosticsExport(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, w := deployProject(t, e, a)
	const key = "sk-ant-diagnostics-secret"
	if err := e.store.SetSetting(ctx, store.SettingAPIKey, key); err != nil {
		t.Fatal(err)
	}
	ring := logbuf.New(10)
	_, _ = ring.Write([]byte(`{"msg":"hello from the log","key":"` + key + `"}` + "\n"))
	e.srv.SetDiagnostics(ring, "v9.9.9")
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	did, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: pid, Commit: "abc", Branch: "prod",
		Trigger: store.TriggerManual, Target: store.TargetNode, Env: store.EnvProd, NodeID: cfg.ProdNodeID})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.FinishDeployment(ctx, did, store.DeployFailed, "script failed", "step 1\nusing "+key+"\n"); err != nil {
		t.Fatal(err)
	}

	if body := a.get("/settings").Body.String(); !strings.Contains(body, `action="/settings/diagnostics"`) {
		t.Fatal("settings page lacks the diagnostics button")
	}
	if rec := a.post("/settings/diagnostics", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	rec := a.post("/settings/diagnostics", url.Values{"confirm": {"yes"}})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Disposition"), "copperforge-diagnostics-") {
		t.Fatalf("export: %d %v", rec.Code, rec.Header())
	}
	gz, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		_, name, _ := strings.Cut(h.Name, "/")
		files[name] = string(b)
	}
	for name, body := range files {
		if strings.Contains(body, key) {
			t.Errorf("%s holds the API key", name)
		}
	}
	nodeDir := "nodes/" + itoa64(cfg.ProdNodeID) + "-prod-1/"
	for name, want := range map[string]string{
		"README.txt":                                      "[secret]",
		"copperforge/info.txt":                            "v9.9.9",
		"copperforge/app.log":                             "hello from the log",
		"copperforge/deployments.txt":                     "script failed",
		"copperforge/deployments/" + itoa64(did) + ".log": "using [secret]",
		nodeDir + "info.txt":                              "prod-1",
		nodeDir + "checks.txt":                            "$ service_logs coppersmith",
	} {
		if !strings.Contains(files[name], want) {
			t.Errorf("%s lacks %q:\n%s", name, want, files[name])
		}
	}
	// The checks are the fixed diagnostics, run as app execs.
	w.mu.Lock()
	n := len(w.execs)
	w.mu.Unlock()
	if n != len(diagNodeChecks) {
		t.Errorf("ran %d node commands, want %d", n, len(diagNodeChecks))
	}
	if evs, _ := e.store.ListEvents(ctx, store.EventFilter{Limit: 5}); len(evs) == 0 || evs[0].Kind != "settings.diagnostics_export" {
		t.Error("export not logged")
	}
}
