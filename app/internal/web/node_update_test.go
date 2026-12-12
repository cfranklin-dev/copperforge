package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"copperforge/internal/nodeagent"
	"copperforge/internal/sandbox/sandboxtest"
	"copperforge/internal/store"
)

// TestNodeUpdateButton covers Update agent on a node's Settings tab (issue
// #131) with the real agent: an approved node only; admin-only with a CSRF
// token; a connected, out-of-date agent the hub holds back (it came back
// on its old version) is updated at once; a deployment to the node holds
// the update until it ends; an offline agent is updated when it
// reconnects; an up-to-date agent gets nothing. Requests are logged with
// the administrator.
func TestNodeUpdateButton(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := httptest.NewServer(e.srv.Handler())
	defer srv.Close()

	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"dev"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	list, _ := e.store.ListNodes(ctx)
	id := list[0].ID
	base := "/nodes/" + strconv.FormatInt(id, 10)

	// Not approved: no button, and the route refuses.
	if page := a.get(base + "/settings").Body.String(); strings.Contains(page, `id="node-update"`) {
		t.Fatal("an invited node shows the Agent card")
	}
	if rec := a.post(base+"/update", nil); rec.Code != http.StatusConflict {
		t.Fatalf("update of an invited node: %d", rec.Code)
	}

	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	dir := t.TempDir()
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(dir, "etc")), Version: "agent-old", Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, BinaryPath: filepath.Join(dir, "coppersmith"),
	}
	fp, err := agent.Enroll(ctx, srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	if rec := a.post(base+"/approve", url.Values{"fingerprint": {fp}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("approve: %d", rec.Code)
	}
	run := func() (chan error, context.CancelFunc) {
		rctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { done <- agent.Run(rctx) }()
		return done, cancel
	}
	restarted := func(done chan error, why string) {
		t.Helper()
		select {
		case err := <-done:
			if !errors.Is(err, nodeagent.ErrRestart) {
				t.Fatalf("%s: Run = %v, want ErrRestart", why, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the agent was not updated", why)
		}
		waitUntil(t, "the old connection to end", func() bool { return !e.srv.nodeHub.Connected(id) })
	}
	stays := func(done chan error, why string) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("%s: the agent was updated (%v)", why, err)
		case <-time.After(300 * time.Millisecond):
		}
	}
	// connected waits for the agent's connection and for the approval's
	// setup to be over (it runs once, on the first connection not sent an
	// update, and fails at once since the agent has no System), so a
	// running setup cannot make the node busy later.
	connected := func() {
		t.Helper()
		waitUntil(t, "connection", func() bool {
			n, _ := e.store.GetNode(ctx, id)
			return e.srv.nodeHub.Connected(id) && n.AgentVersion == agent.Version &&
				n.SetupStatus == store.NodeSetupFailed && !n.SetupWanted && !e.srv.nodeSetupRunning(id)
		})
	}

	// The first connect updates the agent; systemd rolls it back, and the
	// same old version connects again: the hub holds the update back for
	// an hour. (The agent has no System, so the approval's setup fails at
	// once.)
	done, _ := run()
	restarted(done, "first connect")
	done, _ = run()
	connected()
	stays(done, "rolled back")
	page := a.get(base + "/settings").Body.String()
	for _, want := range []string{`id="node-update"`, "update available", `action="` + base + `/update"`, `<button type="submit">Update agent</button>`} {
		if !strings.Contains(page, want) {
			t.Errorf("settings page lacks %q", want)
		}
	}
	if strings.Index(page, `id="node-update"`) > strings.Index(page, `id="node-settings"`) {
		t.Error("the Agent card is not at the top of the Settings tab")
	}

	// Administrators only, with a CSRF token.
	req := postForm(base+"/update", url.Values{})
	req.AddCookie(a.cookie)
	if rec := e.do(req); rec.Code != http.StatusForbidden {
		t.Fatalf("without a CSRF token: %d", rec.Code)
	}
	if rec := e.do(postForm(base+"/update", url.Values{})); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Fatalf("anonymous: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := a.post("/users", url.Values{"username": {"erin"}, "password": {userPassword}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("create portal user: %d", rec.Code)
	}
	if rec := e.userLogin("erin", userPassword).post(base+"/update", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("portal user: %d", rec.Code)
	}
	stays(done, "refused requests")

	// A deployment to the node holds the update until it ends.
	p, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	dep, err := e.store.CreateDeployment(ctx, store.Deployment{ProjectID: p, Commit: "abc", Branch: "main", Trigger: store.TriggerDev,
		Target: store.TargetNode, Env: store.EnvDev, NodeID: id})
	if err != nil {
		t.Fatal(err)
	}
	if rec := a.post(base+"/update", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "warn|A deployment to this node is running") {
		t.Fatalf("during a deployment: %d %q", rec.Code, flashOf(rec))
	}
	stays(done, "during a deployment")
	_ = e.store.FinishDeployment(ctx, dep, store.DeploySucceeded, "", "")
	e.srv.nodeHub.OfferUpdates(ctx) // as startDeployment does when one ends
	restarted(done, "after the deployment")

	// Rolled back again and held back: the button sends it at once.
	done, cancel := run()
	connected()
	stays(done, "rolled back again")
	if rec := a.post(base+"/update", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "ok|Update sent") ||
		rec.Header().Get("Location") != base+"/settings" {
		t.Fatalf("connected: %d %q %q", rec.Code, flashOf(rec), rec.Header().Get("Location"))
	}
	restarted(done, "the button")

	// Offline: it is updated when it reconnects.
	done, cancel = run()
	connected()
	cancel()
	<-done
	waitUntil(t, "disconnect", func() bool { return !e.srv.nodeHub.Connected(id) })
	if rec := a.post(base+"/update", nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(flashOf(rec), "warn|The agent is offline") {
		t.Fatalf("offline: %d %q", rec.Code, flashOf(rec))
	}
	card := a.get(base + "/update").Body.String()
	if !strings.Contains(card, `id="node-update"`) || !strings.Contains(card, `hx-get="`+base+`/update"`) || !strings.Contains(card, "an update is sent when it reconnects") {
		t.Fatalf("offline card:\n%s", card)
	}
	done, _ = run()
	restarted(done, "reconnect after the button")

	// Up to date: nothing to do, nothing logged.
	agent.Version = e.srv.nodeBuilder.Version()
	done, _ = run()
	connected()
	if rec := a.post(base+"/update", nil); rec.Code != http.StatusSeeOther || !strings.Contains(flashOf(rec), "already runs") {
		t.Fatalf("current: %d %q", rec.Code, flashOf(rec))
	}
	card = a.get(base + "/update").Body.String()
	if !strings.Contains(card, "up to date") || !strings.Contains(card, `disabled>Update agent`) || strings.Contains(card, "hx-get") {
		t.Fatalf("current card:\n%s", card)
	}
	stays(done, "up to date")

	evs, _ := e.store.ListEvents(ctx, store.EventFilter{})
	var updates []store.Event
	for _, ev := range evs {
		if ev.Kind == "node.update" {
			updates = append(updates, ev)
		}
	}
	if len(updates) != 3 {
		t.Fatalf("node.update events: %+v", updates)
	}
	for _, ev := range updates {
		if ev.Actor != store.BuiltinAdminName {
			t.Errorf("event without the administrator: %+v", ev)
		}
	}
	if !strings.Contains(updates[0].Message+updates[1].Message+updates[2].Message, "requested: sent") {
		t.Errorf("no sent update logged: %+v", updates)
	}
}
