// Command copperforge runs the Copperforge web application.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"copperforge/internal/backup"
	"copperforge/internal/config"
	"copperforge/internal/container"
	"copperforge/internal/db"
	"copperforge/internal/logbuf"
	"copperforge/internal/sandbox"
	"copperforge/internal/seed"
	"copperforge/internal/store"
	"copperforge/internal/web"

	"golang.org/x/crypto/bcrypt"
)

// version is set at build time by the release script (issue #77):
// -ldflags "-X main.version=v1.2.3".
var version = "dev"

// logRingLines is how many of its own log lines Copperforge keeps for the
// diagnostics export (issue #168).
const logRingLines = 5000

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		if err := serve(); err != nil {
			fmt.Fprintln(os.Stderr, "copperforge:", err)
			os.Exit(1)
		}
	case "runner":
		if err := runner(); err != nil {
			fmt.Fprintln(os.Stderr, "copperforge runner:", err)
			os.Exit(1)
		}
	case "healthcheck":
		os.Exit(healthcheck())
	case "hash-password":
		os.Exit(hashPassword())
	case "version", "--version", "-v":
		fmt.Println("copperforge", version)
	default:
		fmt.Fprintf(os.Stderr, "usage: copperforge [serve|runner|healthcheck|hash-password|version]\n")
		os.Exit(2)
	}
}

func serve() error {
	cfg, err := config.Load()
	inContainer := container.Detected()
	// The container guard (see package container) is lifted only by an
	// explicit AGENTFLOW_ALLOW_NATIVE=true (issue #77).
	if !inContainer && !cfg.Native {
		return fmt.Errorf("refusing to start outside a container; run it with: docker compose -f docker/compose.yaml up\n" +
			"(to run this binary directly on this machine, set AGENTFLOW_ALLOW_NATIVE=true; see docs/deployment.md)")
	}
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	native := !inContainer
	if native {
		base, err := config.UserDataDir()
		if err != nil {
			return fmt.Errorf("find a data directory (set AGENTFLOW_DATA_DIR): %w", err)
		}
		cfg.NativeDefaults(base)
		if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
			return fmt.Errorf("data directory: %w", err)
		}
	}
	// Issue #168: the last log lines are also kept for the diagnostics export.
	logRing := logbuf.New(logRingLines)
	log := slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stdout, logRing), &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)
	log.Info("starting copperforge", "version", version, "native", native, "addr", cfg.Addr, "data_dir", cfg.DataDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Issue #124: an instance import checked by the previous run replaces
	// the database and repositories before anything opens them.
	restored, err := backup.ApplyPending(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("apply the imported instance: %w", err)
	} else if restored {
		log.Warn("restored the imported instance; the replaced data is in "+backup.PreviousDir, "data_dir", cfg.DataDir)
	}

	database, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer database.Close()
	st := store.New(database)
	if restored {
		_ = st.AddEvent(ctx, 0, "warn", "settings.backup_import", "Restored an imported instance export; the replaced data is in "+backup.PreviousDir+" in the data directory")
	}
	log.Info("database ready", "path", cfg.DBPath())
	// Issue #122: the built-in Coder and Summarizer, re-applied at every
	// start; the first start after the upgrade moves the older agents'
	// workflow steps to them and deletes those agents.
	if n, err := seed.Install(ctx, st); err != nil {
		return fmt.Errorf("built-in agents: %w", err)
	} else if n > 0 {
		log.Info("replaced the old agents with the built-in Coder and Summarizer", "removed", n)
	}
	// Issue #70: a local Hello World project to test Copperforge with, once.
	helloWF, helloSteps := seed.HelloWorldWorkflow()
	if ok, err := st.SeedProjectOnce(ctx, seed.HelloWorldFlag, seed.HelloWorldProject(), helloWF, helloSteps); err != nil {
		return fmt.Errorf("seed hello world project: %w", err)
	} else if ok {
		log.Info("created the Hello World test project")
	}
	if cfg.AnthropicAPIKey == "" {
		log.Warn("ANTHROPIC_API_KEY is not set; add a key on the Settings page before running workflows")
	}

	srv, err := web.New(cfg, log, st, nil)
	if err != nil {
		return err
	}
	srv.SetRestart(stop) // an instance import restarts to apply itself
	srv.SetDiagnostics(logRing, version)
	if err := srv.Run(ctx); err != nil {
		return err
	}
	log.Info("shutdown complete")
	return nil
}

// runner serves the sandbox runner API (issue #97): the only process that
// talks to Docker. It runs as its own compose service next to Copperforge.
func runner() error {
	cfg, err := config.LoadRunner()
	if !container.Detected() && !cfg.Native {
		return fmt.Errorf("refusing to start outside a container; it runs as the compose file's runner service (set AGENTFLOW_ALLOW_NATIVE=true to override)")
	}
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Cloudflare tunnels (issue #109): the pinned default cloudflared image
	// unless overridden or turned off.
	tunnelImage := cfg.TunnelImage
	switch tunnelImage {
	case "":
		tunnelImage = sandbox.DefaultTunnelImage
	case config.TunnelsOff:
		tunnelImage = ""
	}
	backend, err := sandbox.NewDocker(sandbox.DockerOptions{Host: cfg.DockerHost, Network: cfg.Network, Instance: cfg.Instance,
		CPUs: cfg.CPUs, MemoryMB: cfg.MemoryMB, Pids: cfg.Pids,
		PublishAddr: cfg.PublishAddr, PublishFrom: cfg.PublishFrom, PublishTo: cfg.PublishTo, TunnelImage: tunnelImage,
		BuildImage: cfg.BuildImage})
	if err != nil {
		return err
	}
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = backend.Ping(pingCtx)
	cancel()
	if err != nil {
		if strings.Contains(err.Error(), "permission denied") {
			return fmt.Errorf("docker is not usable: %w (set AGENTFLOW_DOCKER_GID to the group owning the socket: stat -c %%g /var/run/docker.sock)", err)
		}
		return fmt.Errorf("docker is not usable: %w", err)
	}
	api, err := sandbox.NewServer(backend, sandbox.ServerOptions{Token: cfg.Token, MaxBuilds: cfg.MaxSandboxes, Log: log})
	if err != nil {
		return err
	}
	// Sandboxes were removed (issue #128): containers older versions left
	// (dev sandboxes with published ports, Cloudflare tunnels) are removed.
	if n := api.RemoveLeftovers(ctx); n > 0 {
		log.Info("removed containers left by the removed sandboxes", "count", n)
	}
	srv := &http.Server{Addr: cfg.Addr, Handler: api.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("sandbox runner listening", "version", version, "addr", cfg.Addr, "network", cfg.Network,
		"max_sandboxes", cfg.MaxSandboxes, "cpus", cfg.CPUs, "memory_mb", cfg.MemoryMB, "pids", cfg.Pids, "tunnel_image", tunnelImage)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdown)
	log.Info("sandbox runner stopped")
	return nil
}

// healthcheck probes the local HTTP server; used by the container HEALTHCHECK
// because the distroless runtime image has no curl or wget.
func healthcheck() int {
	addr := os.Getenv("AGENTFLOW_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		fmt.Fprintln(os.Stderr, "healthcheck:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "healthcheck: status", resp.StatusCode)
		return 1
	}
	return 0
}

// hashPassword reads a password from stdin and prints a bcrypt hash for
// AGENTFLOW_ADMIN_PASSWORD_HASH.
func hashPassword() int {
	fmt.Fprintln(os.Stderr, "Enter the admin password, then press Enter:")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(os.Stderr, "hash-password: no input")
		return 1
	}
	pw := strings.TrimRight(line, "\r\n")
	if len(pw) < 12 {
		fmt.Fprintln(os.Stderr, "hash-password: use at least 12 characters")
		return 1
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hash-password:", err)
		return 1
	}
	fmt.Println(string(hash))
	fmt.Fprintln(os.Stderr, "In docker/.env, escape each $ as $$.")
	return 0
}
