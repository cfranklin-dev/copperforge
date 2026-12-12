package web

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"copperforge/internal/config"
	"copperforge/internal/llm"
	"copperforge/internal/nodeagent"
	"copperforge/internal/nodeproto"
	"copperforge/internal/sandbox/sandboxtest"
)

// TestNodeLogs covers phase 4 end to end with the real agent: sources are
// validated and sent to the agent, the Logs tab shows the buffered lines,
// new lines stream as SSE events (HTML-escaped), and Recommend with Claude
// offers suggestions that are added only when ticked.
func TestNodeLogs(t *testing.T) {
	e := newTestEnv(t, withPassword, func(c *config.Config) { c.AnthropicAPIKey = "sk-test" })
	a := e.authed()
	fake := &sandboxtest.Fake{}
	e.srv.runner = fake
	e.srv.nodeBuilder.Build = fake.BuildAgent
	srv := newShellServer(t, e)
	rec := a.post("/nodes", url.Values{"name": {"web-1"}, "role": {"prod"}})
	token := installTokenRe.FindStringSubmatch(rec.Body.String())[1]
	waitUntil(t, "agent build", func() bool { return e.srv.nodeBuilder.Status().Built })
	dir := t.TempDir()
	logFile := filepath.Join(dir, "app.log")
	_ = os.WriteFile(logFile, []byte("booted <ok>\n"), 0o644)
	agent := &nodeagent.Agent{
		Dir: nodeagent.Dir(filepath.Join(dir, "etc")), Version: e.srv.nodeBuilder.Version(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HTTP: nodeagent.NewHTTPClient(), Retry: 20 * time.Millisecond, Sys: &setupSys{files: map[string]string{}},
		Release: func() nodeagent.OSRelease { return nodeagent.OSRelease{ID: "debian", VersionCodename: "bookworm"} },
		TailCommand: func(src nodeproto.LogSource) (*exec.Cmd, error) {
			return exec.Command("tail", "-n", "200", "-F", "--", src.Target), nil
		},
		Inventory: func(context.Context) nodeproto.Inventory {
			return nodeproto.Inventory{LogFiles: []string{logFile, "/var/log/nginx/error.log"}, Services: []string{"nginx.service"}}
		},
	}
	fp, err := agent.Enroll(context.Background(), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _ := e.store.ListNodes(context.Background())
	id := nodes[0].ID
	base := "/nodes/" + strconv.FormatInt(id, 10)
	_ = a.post(base+"/approve", url.Values{"fingerprint": {fp}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Run(ctx) }()
	waitUntil(t, "connection", func() bool { return e.srv.nodeHub.Connected(id) })

	if page := a.get(base + "/logs").Body.String(); !strings.Contains(page, "No logs are monitored yet") {
		t.Fatal("empty Logs tab")
	}
	if rec := a.post(base+"/logs/sources", url.Values{"log_sources": {"/etc/../etc/shadow"}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid source was accepted: %d", rec.Code)
	}
	if rec := a.post(base+"/logs/sources", url.Values{"log_sources": {logFile + "\njournal:nginx.service"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	var page string
	waitUntil(t, "buffered lines on the Logs tab", func() bool {
		page = a.get(base + "/logs").Body.String()
		return strings.Contains(page, "booted &lt;ok&gt;")
	})
	if strings.Contains(page, "booted <ok>") || !strings.Contains(page, `sse-swap="log-0"`) || !strings.Contains(page, "journal:nginx.service") {
		t.Fatalf("Logs tab:\n%s", page)
	}

	// Live lines: open the stream like the browser, then append.
	sctx, stopStream := context.WithCancel(context.Background())
	defer stopStream()
	req, _ := http.NewRequestWithContext(sctx, http.MethodGet, srv.URL+base+"/logs/events", nil)
	req.AddCookie(a.cookie)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	waitUntil(t, "watching", func() bool { return e.srv.logsWatched(id) })
	time.Sleep(100 * time.Millisecond) // the watch message reaches the agent
	f, _ := os.OpenFile(logFile, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString("live <script>x</script>\n")
	f.Close()
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	deadline := time.After(30 * time.Second)
	var event string
	for got := false; !got; {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("stream closed")
			}
			if strings.HasPrefix(l, "event: ") {
				event = strings.TrimPrefix(l, "event: ")
			}
			if strings.Contains(l, "live &lt;script&gt;") {
				got = true
			}
			if strings.Contains(l, "<script>") {
				t.Fatal("an unescaped line was streamed")
			}
		case <-deadline:
			t.Fatal("no live line")
		}
	}
	if event != "log-0" {
		t.Fatalf("event %q", event)
	}
	stopStream() // the tab closes
	waitUntil(t, "unwatched", func() bool { return !e.srv.logsWatched(id) })

	// Recommend with Claude: the inventory goes in the user turn; the reply
	// is checked; suggestions are added only when ticked.
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		if req.OutputSchema == nil || !strings.Contains(req.Prompt, "<inventory>") || !strings.Contains(req.Prompt, "/var/log/nginx/error.log") {
			t.Errorf("request: schema=%v prompt=%q", req.OutputSchema != nil, req.Prompt)
		}
		return llm.Result{StopReason: "end_turn", Text: `{"suggestions":[{"source":"/var/log/nginx/error.log","reason":"Proxy errors."},` +
			`{"source":"docker:ghost","reason":"Not running."},{"source":"` + logFile + `","reason":"Already there."}],"notes":""}`}, nil
	}
	if rec := a.post(base+"/logs/recommend", nil); !strings.Contains(rec.Body.String(), "confirm first") {
		t.Fatal("recommend without confirmation")
	}
	_ = a.post(base+"/logs/recommend", url.Values{"confirm": {"yes"}})
	var card string
	waitUntil(t, "recommendation", func() bool {
		r := a.get(base + "/logs/recommend")
		card = r.Body.String()
		return r.Code == http.StatusOK
	})
	if !strings.Contains(card, `value="/var/log/nginx/error.log" checked`) || !strings.Contains(card, `value="docker:ghost" >`) ||
		!strings.Contains(card, "not found on the server") || strings.Contains(card, `value="`+logFile+`"`) {
		t.Fatalf("card:\n%s", card)
	}
	if rec := a.post(base+"/logs/sources", url.Values{"add": {"/var/log/nginx/error.log"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("add: %d", rec.Code)
	}
	n, _ := e.store.GetNode(context.Background(), id)
	if n.LogSources != logFile+"\njournal:nginx.service\n/var/log/nginx/error.log" {
		t.Fatalf("sources %q", n.LogSources)
	}
}
