// Command coppersmith is the Copperforge node agent (issue #126). It runs
// as root under systemd on a Debian or Ubuntu server:
//
//	coppersmith enroll <copperforge-url> <join-token>   register this server
//	coppersmith install-service                        write the systemd units, enable and start
//	coppersmith run                                    connect and serve (the systemd unit)
//	coppersmith update [--force]                       install the version Copperforge serves now and restart
//	coppersmith uninstall                              remove the agent
//	coppersmith version
//
// Copperforge builds this binary on demand and serves it with an install
// script; see docs/usage.md "Nodes".
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"copperforge/internal/nodeagent"
)

// version is the agent's source hash, set with -ldflags "-X main.version=…".
var version = "dev"

// exitRestart tells systemd (Restart=on-failure) to start the new binary.
const exitRestart = 3

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := nodeagent.New(version, log)
	switch os.Args[1] {
	case "enroll":
		if len(os.Args) != 4 {
			usage()
		}
		fp, err := a.Enroll(ctx, os.Args[2], os.Args[3])
		if err != nil {
			fail(err)
		}
		fmt.Println("Enrolled. Key fingerprint (compare it in Copperforge before approving):")
		fmt.Println("  " + fp)
	case "run":
		err := a.Run(ctx)
		switch {
		case errors.Is(err, nodeagent.ErrRestart):
			log.Info(err.Error())
			os.Exit(exitRestart)
		case errors.Is(err, nodeagent.ErrRevoked), errors.Is(err, context.Canceled):
			log.Info("stopping", "reason", err.Error())
		case err != nil:
			fail(err)
		}
	case "install-service":
		if err := a.InstallService(ctx); err != nil {
			fail(err)
		}
	case "update":
		force := false
		for _, arg := range os.Args[2:] {
			if arg != "--force" && arg != "-f" {
				usage()
			}
			force = true
		}
		if os.Geteuid() != 0 {
			fail(errors.New("run this as root (sudo coppersmith update)"))
		}
		if err := a.UpdateNow(ctx, nodeagent.UpdateOptions{Force: force, Out: os.Stdout}); err != nil {
			fail(err)
		}
	case "uninstall":
		if err := a.Uninstall(ctx, true); err != nil {
			fail(err)
		}
		fmt.Println("The coppersmith agent was removed. The coppersmith user, Docker and deployed apps were left in place.")
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: coppersmith enroll <copperforge-url> <join-token> | install-service | run | update [--force] | uninstall | version")
	os.Exit(2)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "coppersmith:", err)
	os.Exit(1)
}
