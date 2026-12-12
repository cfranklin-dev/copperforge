package nodeagent

import (
	"context"
	"io/fs"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"copperforge/internal/nodeproto"
)

// CollectInventory lists what the node could monitor, for "Recommend with
// Claude" (issue #126 phase 4): running services, coppersmith's
// containers, listening sockets, and log files under /var/log (names
// only, read as root from that fixed directory) and ~coppersmith/apps
// (listed as coppersmith, never by root). Every command is read-only.
func CollectInventory(ctx context.Context) nodeproto.Inventory {
	var inv nodeproto.Inventory
	if out, err := exec.CommandContext(ctx, "systemctl", "list-units", "--type=service", "--state=running", "--no-legend", "--plain").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				inv.Services = append(inv.Services, f[0])
			}
		}
	}
	if out, err := exec.CommandContext(ctx, "ss", "-Hltnp").Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			f := strings.Fields(line)
			if len(f) >= 4 {
				proc := ""
				if len(f) >= 6 {
					proc = f[5]
				}
				inv.Listening = append(inv.Listening, strings.TrimSpace(f[3]+" "+proc))
			}
		}
	}
	_ = filepath.WalkDir("/var/log", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && strings.Count(p, "/") > 3 {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() && isCurrentLog(p) {
			inv.LogFiles = append(inv.LogFiles, p)
		}
		if len(inv.LogFiles) >= 300 {
			return filepath.SkipAll
		}
		return nil
	})
	if u, err := lookupAppUser(); err == nil {
		if out, err := u.asUser(exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Names}} {{.Image}}")).Output(); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line != "" {
					inv.Containers = append(inv.Containers, line)
				}
			}
		}
		cmd := u.asUser(exec.CommandContext(ctx, "find", AppHome+"/apps", "-maxdepth", "4", "-type", "f", "-name", "*.log"))
		if out, err := cmd.Output(); err == nil {
			for _, p := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if p != "" {
					inv.LogFiles = append(inv.LogFiles, p)
				}
			}
		}
	}
	sort.Strings(inv.Services)
	return inv
}

// isCurrentLog leaves out rotated and compressed files.
func isCurrentLog(p string) bool {
	base := filepath.Base(p)
	for _, suf := range []string{".gz", ".xz", ".zst", ".old", ".bak"} {
		if strings.HasSuffix(base, suf) {
			return false
		}
	}
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		if rest := base[i+1:]; rest != "" && strings.Trim(rest, "0123456789") == "" {
			return false // syslog.1
		}
	}
	return !strings.HasPrefix(base, "lastlog") && base != "btmp" && base != "wtmp" && base != "faillog" && !strings.HasSuffix(base, ".journal")
}
