package nodeagent

import (
	"bufio"
	"context"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/nodeproto"
)

// OSRelease is the part of /etc/os-release the agent uses.
type OSRelease struct {
	ID, IDLike, VersionID, PrettyName string
	VersionCodename, UbuntuCodename   string
}

// ParseOSRelease parses /etc/os-release.
func ParseOSRelease(s string) OSRelease {
	var r OSRelease
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"'`)
		switch k {
		case "ID":
			r.ID = v
		case "ID_LIKE":
			r.IDLike = v
		case "VERSION_ID":
			r.VersionID = v
		case "PRETTY_NAME":
			r.PrettyName = v
		case "VERSION_CODENAME":
			r.VersionCodename = v
		case "UBUNTU_CODENAME":
			r.UbuntuCodename = v
		}
	}
	return r
}

// Supported reports whether the distribution is Debian or Ubuntu (or
// derived from them), the only ones the agent sets up.
func (r OSRelease) Supported() bool {
	if r.ID == "debian" || r.ID == "ubuntu" {
		return true
	}
	for _, f := range strings.Fields(r.IDLike) {
		if f == "debian" || f == "ubuntu" {
			return true
		}
	}
	return false
}

// ReadOSRelease reads the running system's os-release.
func ReadOSRelease() OSRelease {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		b, _ = os.ReadFile("/usr/lib/os-release")
	}
	return ParseOSRelease(string(b))
}

// ParseMeminfo returns MemTotal and MemAvailable from /proc/meminfo, in
// bytes.
func ParseMeminfo(s string) (total, avail int64) {
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		n, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = n * 1024
		case "MemAvailable:":
			avail = n * 1024
		}
	}
	return total, avail
}

// ParseUptime returns the seconds in /proc/uptime.
func ParseUptime(s string) int64 {
	f := strings.Fields(s)
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

// CollectFacts describes the running system.
func CollectFacts(version string) nodeproto.Facts {
	rel := ReadOSRelease()
	host, _ := os.Hostname()
	f := nodeproto.Facts{
		Hostname: host, OSID: rel.ID, OSVersion: rel.VersionID, OSName: rel.PrettyName,
		Arch: runtime.GOARCH, CPUs: runtime.NumCPU(), Version: version, CollectedAt: time.Now().UTC(),
	}
	if b, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		f.Kernel = strings.TrimSpace(string(b))
	}
	if b, err := os.ReadFile("/proc/meminfo"); err == nil {
		f.MemTotal, f.MemFree = ParseMeminfo(string(b))
	}
	if b, err := os.ReadFile("/proc/uptime"); err == nil {
		f.Uptime = ParseUptime(string(b))
	}
	f.DiskTotal, f.DiskFree = diskUsage("/")
	if os.Geteuid() == 0 {
		probeSetup(context.Background(), OS{}, &f)
	}
	return f
}

// probeSetup adds the setup state (phase 2) to the facts. It runs only as
// root (the installed agent); every probe is read-only.
func probeSetup(ctx context.Context, sys System, f *nodeproto.Facts) {
	f.RebootRequired = sys.Exists("/var/run/reboot-required")
	f.SSHPorts = (&Setup{Sys: sys}).sshPorts(ctx)
	if out, err := sys.Output(ctx, "ufw", "status"); err == nil {
		f.Firewall = "inactive"
		if strings.Contains(out, "Status: active") {
			f.Firewall = "active"
		}
	}
	if b, err := sys.ReadFile(autoUpgradesPath); err == nil {
		f.AutoUpgrades = strings.Contains(string(b), `Unattended-Upgrade "1"`)
	}
	if _, err := sys.Output(ctx, "id", "-u", AppUser); err == nil {
		f.User = true
		st := &Setup{Sys: sys}
		if st.uid, err = st.idOf(ctx, "-u"); err == nil {
			f.Docker = st.dockerRunning(ctx)
		}
	}
}
