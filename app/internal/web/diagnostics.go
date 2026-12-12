package web

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/deploy"
	"copperforge/internal/llm"
	"copperforge/internal/logbuf"
	"copperforge/internal/store"
)

// Diagnostics export (issue #168): one button on the Settings page that
// downloads a .tar.gz with what is needed to debug the instance and its
// nodes: Copperforge's last log lines (kept in memory, logbuf), recent
// events, runs and deployments with their errors, and for every node its
// state, its monitored logs and the troubleshooter's fixed read-only
// diagnostics run through its agent as coppersmith (deploy.Diagnostics,
// never anything else). Every file is scrubbed of each secret Copperforge
// stores (store.KnownSecrets) and of database passwords by shape
// (deploy.Scrub), but application logs may still hold secrets an app
// writes there, which the page says.

const (
	diagEvents      = 500
	diagRuns        = 200
	diagDeployments = 30 // per project
	diagDeployLogs  = 10 // failed deployments whose log is included, per project
	diagNodeTimeout = 90 * time.Second
)

// diagNodeChecks are the diagnostics run on every connected node, in order.
// The apps run in coppersmith's rootless Docker, a user service, so the
// system journal of docker would show the wrong daemon; docker_info and
// containers ask coppersmith's.
var diagNodeChecks = []map[string]any{
	{"check": "system"},
	{"check": "docker_info"},
	{"check": "containers"},
	{"check": "ports"},
	{"check": "service_status", "unit": "coppersmith"},
	{"check": "service_logs", "unit": "coppersmith", "lines": 300},
}

// SetDiagnostics hands the server its in-memory log and version for the
// diagnostics export.
func (s *Server) SetDiagnostics(ring *logbuf.Ring, version string) {
	s.logRing = ring
	s.version = version
}

var diagFileName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// handleDiagnosticsExport streams the diagnostics archive.
func (s *Server) handleDiagnosticsExport(w http.ResponseWriter, r *http.Request) {
	if !s.confirmed(w, r, "Download diagnostics") {
		return
	}
	ctx := r.Context()
	secrets, err := s.store.KnownSecrets(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, v := range []string{s.cfg.AnthropicAPIKey, s.cfg.RunnerToken, s.cfg.UpdaterToken, s.cfg.AdminPassword, s.cfg.AdminPasswordHash} {
		if v != "" {
			secrets = append(secrets, v)
		}
	}
	files := s.diagnosticFiles(ctx)
	name := "copperforge-diagnostics-" + time.Now().UTC().Format("20060102-150405")
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.tar.gz"`)
	w.Header().Set("Cache-Control", "no-store")
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	now := time.Now()
	for _, f := range files {
		body := []byte(deploy.Scrub(f.body, secrets...))
		if err := tw.WriteHeader(&tar.Header{Name: name + "/" + f.name, Mode: 0o600, Size: int64(len(body)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			break
		}
		if _, err := tw.Write(body); err != nil {
			break
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	_ = s.store.AddEvent(context.WithoutCancel(ctx), 0, "info", "settings.diagnostics_export", fmt.Sprintf("Downloaded the diagnostics export (%d files)", len(files)))
}

type diagFile struct{ name, body string }

// diagnosticFiles gathers the archive's files. Failures become text in the
// files rather than failing the export.
func (s *Server) diagnosticFiles(ctx context.Context) []diagFile {
	files := []diagFile{
		{"README.txt", diagReadme},
		{"copperforge/info.txt", s.diagInfo(ctx)},
	}
	if s.logRing != nil {
		files = append(files, diagFile{"copperforge/app.log", string(s.logRing.Lines())})
	}
	files = append(files,
		diagFile{"copperforge/events.txt", s.diagEvents(ctx)},
		diagFile{"copperforge/runs.txt", s.diagRuns(ctx)})
	files = append(files, s.diagDeployments(ctx)...)
	return append(files, s.diagNodes(ctx)...)
}

const diagReadme = `Copperforge diagnostics export (issue #168)

copperforge/info.txt         version, runtime and instance settings (no secrets)
copperforge/app.log          Copperforge's last log lines (JSON, oldest first; kept in memory since the last start)
copperforge/events.txt       the latest audit events
copperforge/runs.txt         the latest runs with their errors
copperforge/deployments.txt  the latest deployments of every project; logs of recent failed ones in deployments/
nodes/<node>/info.txt        the node's state, setup and facts
nodes/<node>/checks.txt      read-only diagnostics run on the node by its agent as coppersmith (when connected)
nodes/<node>/logs.txt        the node's monitored logs (when connected)

Every secret Copperforge stores has been replaced with [secret], and database
passwords by shape. Application and service logs can still contain secrets an
application writes there: look through the files before sharing them.
`

func (s *Server) diagInfo(ctx context.Context) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Generated:        %s\n", time.Now().UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Version:          %s\n", s.version)
	fmt.Fprintf(&b, "Go:               %s %s/%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "Workers:          %d\n", s.cfg.Workers)
	fmt.Fprintf(&b, "Goroutines:       %d\n", runtime.NumGoroutine())
	if on, err := s.store.DeploymentsEnabled(ctx); err == nil {
		fmt.Fprintf(&b, "Deployments:      %v\n", on)
	}
	key, _ := s.APIKey(ctx)
	fmt.Fprintf(&b, "API key set:      %v\n", key != "")
	fmt.Fprintf(&b, "Default model:    %s\n", llm.DefaultModel)
	if projects, err := s.store.ListProjects(ctx); err == nil {
		fmt.Fprintf(&b, "\nProjects (%d):\n", len(projects))
		for _, p := range projects {
			fmt.Fprintf(&b, "  #%d %s  branch=%s remote=%v push=%v\n", p.ID, p.Name, p.DefaultBranch, p.RepoURL != "", p.GitPush)
		}
	}
	return b.String()
}

func (s *Server) diagEvents(ctx context.Context) string {
	events, err := s.store.ListEvents(ctx, store.EventFilter{Limit: diagEvents})
	if err != nil {
		return "Could not list events: " + err.Error() + "\n"
	}
	var b strings.Builder
	for i := len(events) - 1; i >= 0; i-- { // oldest first, like a log
		e := events[i]
		actor := e.Actor
		if actor == "" {
			actor = "-"
		}
		run := ""
		if e.RunID != nil {
			run = " run=" + strconv.FormatInt(*e.RunID, 10)
		}
		fmt.Fprintf(&b, "%s %-5s %s project=%d%s actor=%s %s\n", e.CreatedAt.UTC().Format(time.RFC3339), e.Level, e.Kind, e.ProjectID, run, actor, diagIndent(e.Message))
	}
	return b.String()
}

func (s *Server) diagRuns(ctx context.Context) string {
	runs, err := s.store.ListRuns(ctx, store.RunFilter{Limit: diagRuns})
	if err != nil {
		return "Could not list runs: " + err.Error() + "\n"
	}
	var b strings.Builder
	for _, r := range runs {
		fmt.Fprintf(&b, "#%d %s %s project=%q workflow=%q trigger=%s", r.ID, r.CreatedAt.UTC().Format(time.RFC3339), r.Status, r.ProjectName, r.WorkflowName, r.Trigger)
		if r.Error != "" {
			fmt.Fprintf(&b, "\n    error: %s", diagIndent(r.Error))
		}
		if r.GitError != "" {
			fmt.Fprintf(&b, "\n    git error: %s", diagIndent(r.GitError))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (s *Server) diagDeployments(ctx context.Context) []diagFile {
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return []diagFile{{"copperforge/deployments.txt", "Could not list projects: " + err.Error() + "\n"}}
	}
	var b strings.Builder
	var out []diagFile
	for _, p := range projects {
		list, err := s.store.ListDeployments(ctx, p.ID, diagDeployments)
		if err != nil || len(list) == 0 {
			continue
		}
		fmt.Fprintf(&b, "== %s (#%d)\n", p.Name, p.ID)
		logs := 0
		for _, d := range list {
			fmt.Fprintf(&b, "#%d %s %s env=%s node=%d commit=%s trigger=%s review=%s\n", d.ID, d.CreatedAt.UTC().Format(time.RFC3339), d.Status, d.Env, d.NodeID, d.Short(), d.Trigger, d.ReviewStatus)
			if d.Error != "" {
				fmt.Fprintf(&b, "    error: %s\n", diagIndent(d.Error))
			}
			if d.Status == store.DeployFailed && logs < diagDeployLogs {
				if full, err := s.store.GetDeployment(ctx, d.ID); err == nil && full.Log != "" {
					logs++
					out = append(out, diagFile{fmt.Sprintf("copperforge/deployments/%d.log", d.ID), full.Log})
				}
			}
		}
		b.WriteByte('\n')
	}
	return append([]diagFile{{"copperforge/deployments.txt", b.String()}}, out...)
}

// diagNodes gathers every node's files, the nodes in parallel.
func (s *Server) diagNodes(ctx context.Context) []diagFile {
	nodes, err := s.store.ListNodes(ctx)
	if err != nil {
		return []diagFile{{"nodes/error.txt", "Could not list nodes: " + err.Error() + "\n"}}
	}
	results := make([][]diagFile, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = s.diagNode(ctx, n)
		}()
	}
	wg.Wait()
	var out []diagFile
	for _, r := range results {
		out = append(out, r...)
	}
	return out
}

func (s *Server) diagNode(ctx context.Context, n store.Node) []diagFile {
	dir := "nodes/" + strconv.FormatInt(n.ID, 10) + "-" + strings.Trim(diagFileName.ReplaceAllString(n.Name, "_"), "_") + "/"
	_, connected, _ := s.deployer.Nodes.Node(ctx, n.ID) // the agent is connected
	var b strings.Builder
	fmt.Fprintf(&b, "Name:          %s\nRole:          %s\nStatus:        %s\nConnected:     %v\n", n.Name, n.Role, n.Status, connected)
	fmt.Fprintf(&b, "Hostname:      %s\nAddress:       %s\nOS:            %s %s (%s)\n", n.Hostname, n.EnrollIP, n.OSID, n.OSVersion, n.Arch)
	fmt.Fprintf(&b, "Agent:         %s (this Copperforge offers %s)\n", n.AgentVersion, s.nodeBuilder.Version())
	if n.LastSeenAt != nil {
		fmt.Fprintf(&b, "Last seen:     %s\n", n.LastSeenAt.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "Docker:        %v\nFirewall:      %v\nExtra ports:   %s\nAuto upgrades: %v\n", n.Docker, n.Firewall, n.ExtraPorts, n.AutoUpgrades)
	fmt.Fprintf(&b, "Setup:         %s", n.SetupStatus)
	if n.SetupError != "" {
		fmt.Fprintf(&b, " (%s)", diagIndent(n.SetupError))
	}
	b.WriteString("\n")
	if n.Facts != "" {
		var facts any
		if json.Unmarshal([]byte(n.Facts), &facts) == nil {
			if pretty, err := json.MarshalIndent(facts, "", "  "); err == nil {
				fmt.Fprintf(&b, "\nFacts:\n%s\n", pretty)
			}
		}
	}
	if n.SetupLog != "" {
		fmt.Fprintf(&b, "\nSetup log:\n%s\n", n.SetupLog)
	}
	out := []diagFile{{dir + "info.txt", b.String()}}
	if !connected {
		return out
	}
	nctx, cancel := context.WithTimeout(ctx, diagNodeTimeout)
	defer cancel()
	checks := s.deployer.NodeChecks(n.ID, deploy.AppPath("diagnostics"), nil, len(diagNodeChecks))
	var c strings.Builder
	for i, in := range diagNodeChecks {
		raw, _ := json.Marshal(in)
		res := checks.Run(nctx, llm.ToolCall{ID: "diag-" + strconv.Itoa(i), Name: deploy.DevNodeCheck, Input: raw})
		label := strings.TrimPrefix(res.Summary, "diagnostic: ")
		fmt.Fprintf(&c, "$ %s\n%s\n\n", label, strings.TrimRight(res.Content, "\n"))
		if nctx.Err() != nil {
			c.WriteString("(stopped: the node took too long)\n")
			break
		}
	}
	out = append(out, diagFile{dir + "checks.txt", c.String()})
	if logs := s.logsTab(nctx, n); len(logs.Sources) > 0 || logs.Error != "" {
		var l strings.Builder
		if logs.Error != "" {
			l.WriteString(logs.Error + "\n\n")
		}
		for _, src := range logs.Sources {
			fmt.Fprintf(&l, "== %s %s\n%s\n", src.Source, src.Status, src.Lines)
		}
		out = append(out, diagFile{dir + "logs.txt", l.String()})
	}
	return out
}

func diagIndent(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), "\n", "\n      ")
}
