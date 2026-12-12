package nodeagent

import (
	"context"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/nodeproto"
)

// fakeSys is an in-memory System: files, a command log, and scripted
// command results.
type fakeSys struct {
	mu       sync.Mutex
	files    map[string]string
	cmds     []string
	userUp   bool // the coppersmith user exists
	docker   bool // rootless Docker answers
	ufwOn    bool
	sshd     string // `sshd -T` output; "" fails
	failRun  map[string]bool
	written  []string // paths written as root
	runCount int
	// The root Docker daemon: active after docker-ce is installed, with
	// rootContainers running containers.
	rootDocker     bool
	rootContainers int
	ss             string // `ss -Hltnp` output
	installed      bool   // dpkg-query reports every package installed
}

func newFakeSys() *fakeSys {
	return &fakeSys{files: map[string]string{"/etc/subuid": "admin:100000:65536\n", "/etc/subgid": "admin:100000:65536\n"},
		sshd: "port 2222\nlistenaddress 0.0.0.0\n", failRun: map[string]bool{}}
}

func (f *fakeSys) Run(_ context.Context, log io.Writer, _ []string, name string, args ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.cmds = append(f.cmds, cmd)
	for prefix := range f.failRun {
		if strings.HasPrefix(cmd, prefix) {
			return errors.New("exit status 1")
		}
	}
	switch {
	case name == "useradd":
		f.userUp = true
	case strings.Contains(cmd, "dockerd-rootless-setuptool.sh install"):
		f.docker = true
	case name == "loginctl":
		f.files["/run/user/1001/bus"] = ""
	case cmd == "ufw --force enable":
		f.ufwOn = true
	case cmd == "ufw disable":
		f.ufwOn = false
	case strings.HasPrefix(cmd, "apt-get -o DPkg::Lock::Timeout=300 install -y docker-ce "):
		f.rootDocker = true
	case cmd == "systemctl disable --now docker.service docker.socket":
		f.rootDocker = false
	}
	_, _ = io.WriteString(log, "ran "+cmd+"\n")
	return nil
}

func (f *fakeSys) Output(_ context.Context, name string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmd := name + " " + strings.Join(args, " ")
	switch {
	case name == "id":
		if !f.userUp {
			return "", errors.New("no such user")
		}
		return "1001\n", nil
	case name == "runuser" && strings.Contains(cmd, "docker info"):
		if !f.docker {
			return "", errors.New("cannot connect")
		}
		return "27.3.1 [name=seccomp,profile=builtin name=rootless name=cgroupns]\n", nil
	case name == "sshd":
		if f.sshd == "" {
			return "", errors.New("sshd: not found")
		}
		return f.sshd, nil
	case name == "ufw":
		if f.ufwOn {
			return "Status: active\n", nil
		}
		return "Status: inactive\n", nil
	case cmd == "systemctl is-active docker.service":
		if f.rootDocker {
			return "active\n", nil
		}
		return "inactive\n", errors.New("exit status 3")
	case strings.HasPrefix(cmd, "docker -H unix:///var/run/docker.sock ps -q"):
		return strings.Repeat("abc123\n", f.rootContainers), nil
	case name == "ss":
		return f.ss, nil
	case name == "dpkg-query":
		if f.installed {
			return "install ok installed", nil
		}
		return "", errors.New("not installed")
	case name == "getent":
		return args[1] + ":x:4:\n", nil
	case name == "systemctl":
		return "", errors.New("unit not found")
	}
	return "", errors.New("unexpected command " + cmd)
}

func (f *fakeSys) ReadFile(p string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.files[p]
	if !ok {
		return nil, os.ErrNotExist
	}
	return []byte(b), nil
}

func (f *fakeSys) WriteFile(p string, data []byte, _ os.FileMode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.written = append(f.written, p)
	f.files[p] = string(data)
	return nil
}

func (f *fakeSys) MkdirAll(string, os.FileMode) error { return nil }

func (f *fakeSys) Remove(p string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, p)
	return nil
}

func (f *fakeSys) Exists(p string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.files[p]
	return ok
}

func (f *fakeSys) ran(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

// recorder is a Reporter that keeps the steps' final states.
type recorder struct {
	strings.Builder
	states map[string]string
	detail map[string]string
}

func newRecorder() *recorder {
	return &recorder{states: map[string]string{}, detail: map[string]string{}}
}

func (r *recorder) Step(step, state, detail string) { r.states[step], r.detail[step] = state, detail }

var debian12 = OSRelease{ID: "debian", VersionID: "12", VersionCodename: "bookworm", PrettyName: "Debian 12"}

func TestSetupFreshServer(t *testing.T) {
	sys := newFakeSys()
	rec := newRecorder()
	st := &Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}
	cfg := nodeproto.SetupConfig{Docker: true, Firewall: true, ExtraPorts: []nodeproto.FirewallPort{{Port: 8080, Proto: "tcp"}, {Port: 51820, Proto: "udp"}}, AutoUpgrades: true}
	if err := st.Run(context.Background(), cfg); err != nil {
		t.Fatalf("setup: %v\n%s", err, rec.String())
	}
	for _, s := range nodeproto.SetupSteps {
		if rec.states[s] != nodeproto.StateOK {
			t.Errorf("step %s = %s (%s)", s, rec.states[s], rec.detail[s])
		}
	}
	if !sys.ran("useradd --create-home --shell /bin/bash --user-group coppersmith") {
		t.Error("user not created")
	}
	if !sys.ran("usermod -aG adm coppersmith") || !sys.ran("usermod -aG systemd-journal coppersmith") {
		t.Error("coppersmith not added to the log reader groups")
	}
	if sys.files["/etc/subuid"] != "admin:100000:65536\ncoppersmith:165536:65536\n" {
		t.Errorf("subuid %q", sys.files["/etc/subuid"])
	}
	if !strings.Contains(sys.files[dockerSourcesPath], "URIs: https://download.docker.com/linux/debian\nSuites: bookworm\n") ||
		!strings.Contains(sys.files[dockerSourcesPath], "Architectures: amd64") || sys.files[dockerKeyPath] != string(dockerKey) {
		t.Errorf("docker repo: %q", sys.files[dockerSourcesPath])
	}
	if !strings.HasPrefix(string(dockerKey), "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		t.Error("the embedded Docker key is not an armored public key")
	}
	if !sys.ran("systemctl disable --now docker.service docker.socket") || !sys.ran("loginctl enable-linger coppersmith") {
		t.Error("root daemon not disabled or lingering not enabled")
	}
	if !sys.ran("dpkg --configure -a") || !sys.ran("sysctl -p "+sysctlPath) || sys.ran("sysctl --system") {
		t.Errorf("dpkg/sysctl: %v", sys.cmds)
	}
	if !strings.Contains(sys.files[sysctlPath], "net.ipv4.ip_unprivileged_port_start=80") {
		t.Error("sysctl not written")
	}
	if _, ok := sys.files[apparmorPath]; ok {
		t.Error("AppArmor profile written on Debian")
	}
	if !sys.ran("runuser -u coppersmith -- sh -c") || !sys.ran("runuser -u coppersmith -- mkdir -p -m 0750 /home/coppersmith/apps") {
		t.Errorf("home not set up as coppersmith: %v", sys.cmds)
	}
	// Root never writes in the user's home (a planted symlink could point
	// anywhere); only system paths.
	for _, p := range sys.written {
		if !strings.HasPrefix(p, "/etc/") {
			t.Errorf("root wrote %s", p)
		}
	}
	for _, want := range []string{"ufw allow 2222/tcp", "ufw allow 80/tcp", "ufw allow 443/tcp", "ufw allow 8080/tcp", "ufw allow 51820/udp", "ufw --force enable"} {
		if !sys.ran(want) {
			t.Errorf("missing %q", want)
		}
	}
	// SSH is allowed before the default policy turns to deny.
	if i, j := slices.Index(sys.cmds, "ufw allow 2222/tcp"), slices.Index(sys.cmds, "ufw default deny incoming"); i < 0 || j < i {
		t.Errorf("SSH allowed after the deny policy: %v", sys.cmds)
	}
	if !strings.Contains(sys.files[autoUpgradesPath], `Unattended-Upgrade "1"`) || !strings.Contains(sys.files[noRebootPath], `Automatic-Reboot "false"`) {
		t.Error("unattended upgrades not configured")
	}

	// Again, without the extra ports: nothing reinstalled, the ports closed.
	sys.cmds = nil
	cfg.ExtraPorts = nil
	if err := st.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if sys.ran("useradd") || sys.ran("apt-get -o DPkg::Lock::Timeout=300 install -y docker-ce") || sys.ran("runuser -u coppersmith -- env HOME") {
		t.Errorf("a second run reinstalled things: %v", sys.cmds)
	}
	if !sys.ran("ufw delete allow 8080/tcp") || !sys.ran("ufw delete allow 51820/udp") || sys.ran("ufw allow 8080/tcp") {
		t.Errorf("ports not closed: %v", sys.cmds)
	}
	if sys.ran("ufw delete allow 2222/tcp") {
		t.Error("an SSH port was closed")
	}
	if strings.Count(sys.files["/etc/subuid"], "coppersmith:") != 1 {
		t.Error("subordinate IDs added twice")
	}
}

func TestSetupFirewallNeedsSSHPort(t *testing.T) {
	sys := newFakeSys()
	sys.sshd = ""
	rec := newRecorder()
	err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(),
		nodeproto.SetupConfig{Firewall: true, AutoUpgrades: true})
	if err == nil || rec.states[nodeproto.StepFirewall] != nodeproto.StateFailed {
		t.Fatalf("firewall without the SSH port: %v %v", err, rec.states)
	}
	if sys.ran("ufw --force enable") || sys.ran("ufw default deny") {
		t.Fatal("ufw was turned on without knowing the SSH port")
	}
	// The other steps still ran.
	if rec.states[nodeproto.StepUpgrades] != nodeproto.StateOK || rec.states[nodeproto.StepDocker] != nodeproto.StateSkipped {
		t.Fatalf("states %v", rec.states)
	}
}

func TestSetupTurnsThingsOff(t *testing.T) {
	sys := newFakeSys()
	sys.ufwOn, sys.userUp = true, true
	sys.files[autoUpgradesPath] = "on"
	rec := newRecorder()
	if err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{}); err != nil {
		t.Fatal(err)
	}
	if !sys.ran("ufw disable") || sys.ufwOn {
		t.Error("ufw not disabled")
	}
	if !strings.Contains(sys.files[autoUpgradesPath], `Unattended-Upgrade "0"`) {
		t.Error("upgrades not turned off")
	}
	if sys.ran("apt-get") {
		t.Errorf("turning things off installed packages: %v", sys.cmds)
	}
	if rec.states[nodeproto.StepDocker] != nodeproto.StateSkipped || !strings.Contains(rec.detail[nodeproto.StepDocker], "nothing was removed") {
		t.Errorf("docker off: %v", rec.detail)
	}
}

// TestSetupUbuntuAppArmor covers rootlesskit's AppArmor profile under
// Ubuntu's user-namespace restriction: the setup's own profile without a
// distribution one (or with it disabled); with Ubuntu's, only that one,
// a stale copy of the setup's being unloaded and removed, since two
// profiles attaching /usr/bin/rootlesskit conflict.
func TestSetupUbuntuAppArmor(t *testing.T) {
	noble := OSRelease{ID: "ubuntu", VersionID: "24.04", VersionCodename: "noble", UbuntuCodename: "noble", PrettyName: "Ubuntu 24.04"}
	run := func(t *testing.T, files map[string]string) *fakeSys {
		t.Helper()
		sys := newFakeSys()
		sys.files["/proc/sys/kernel/apparmor_restrict_unprivileged_userns"] = "1\n"
		for p, b := range files {
			sys.files[p] = b
		}
		rec := newRecorder()
		if err := (&Setup{Sys: sys, OS: noble, Arch: "arm64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Docker: true}); err != nil {
			t.Fatalf("%v\n%s", err, rec.String())
		}
		return sys
	}
	t.Run("own", func(t *testing.T) {
		sys := run(t, nil)
		if !strings.Contains(sys.files[dockerSourcesPath], "linux/ubuntu\nSuites: noble") || !strings.Contains(sys.files[dockerSourcesPath], "arm64") {
			t.Errorf("sources %q", sys.files[dockerSourcesPath])
		}
		if !strings.Contains(sys.files[apparmorPath], `"/usr/bin/rootlesskit" flags=(unconfined)`) || !sys.ran("apparmor_parser -r "+apparmorPath) {
			t.Error("rootlesskit AppArmor profile missing")
		}
	})
	t.Run("distro", func(t *testing.T) {
		sys := run(t, map[string]string{distroAppArmor: "profile rootlesskit /usr/bin/rootlesskit flags=(unconfined) {}\n"})
		if _, ok := sys.files[apparmorPath]; ok || sys.ran("apparmor_parser -r "+apparmorPath) || !sys.ran("apparmor_parser -r "+distroAppArmor) {
			t.Errorf("distribution profile not used alone: %v", sys.cmds)
		}
	})
	t.Run("stale", func(t *testing.T) {
		sys := run(t, map[string]string{distroAppArmor: "profile rootlesskit /usr/bin/rootlesskit flags=(unconfined) {}\n", apparmorPath: rootlesskitProfile})
		if _, ok := sys.files[apparmorPath]; ok || !sys.ran("apparmor_parser -R "+apparmorPath) || !sys.ran("apparmor_parser -r "+distroAppArmor) {
			t.Errorf("stale profile not unloaded and removed: %v", sys.cmds)
		}
		i := slices.IndexFunc(sys.cmds, func(c string) bool { return c == "apparmor_parser -R "+apparmorPath })
		j := slices.IndexFunc(sys.cmds, func(c string) bool { return strings.Contains(c, "dockerd-rootless-setuptool.sh install") })
		if i < 0 || j < i {
			t.Errorf("the profile is fixed after the setup tool ran: %v", sys.cmds)
		}
	})
	t.Run("distro disabled", func(t *testing.T) {
		sys := run(t, map[string]string{distroAppArmor: "x", distroAppArmorOff: "x"})
		if !sys.ran("apparmor_parser -r "+apparmorPath) || sys.ran("apparmor_parser -r "+distroAppArmor) {
			t.Errorf("own profile not used: %v", sys.cmds)
		}
	})
}

func TestSetupRefusesOthers(t *testing.T) {
	rec := newRecorder()
	if err := (&Setup{Sys: newFakeSys(), OS: OSRelease{ID: "fedora"}, Out: rec}).Run(context.Background(), nodeproto.SetupConfig{}); err == nil {
		t.Fatal("Fedora was set up")
	}
	if err := (&Setup{Sys: newFakeSys(), OS: debian12, Out: rec}).Run(context.Background(), nodeproto.SetupConfig{ExtraPorts: []nodeproto.FirewallPort{{Port: 70000, Proto: "tcp"}}}); err == nil {
		t.Fatal("an invalid port was accepted")
	}
}

func TestSetupUserFailureStops(t *testing.T) {
	sys := newFakeSys()
	sys.failRun["useradd"] = true
	rec := newRecorder()
	if err := (&Setup{Sys: sys, OS: debian12, Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Docker: true, Firewall: true}); err == nil {
		t.Fatal("no error")
	}
	if rec.states[nodeproto.StepUser] != nodeproto.StateFailed || rec.states[nodeproto.StepDocker] != nodeproto.StateSkipped || sys.ran("apt-get") {
		t.Fatalf("states %v cmds %v", rec.states, sys.cmds)
	}
}

func TestParseSSHPorts(t *testing.T) {
	if got := ParseSSHDPorts("port 22\nport 2222\nport 22\naddressfamily any\n"); !slices.Equal(got, []int{22, 2222}) {
		t.Fatalf("sshd -T: %v", got)
	}
	ss := `LISTEN 0 128 0.0.0.0:2200 0.0.0.0:* users:(("sshd",pid=812,fd=3))
LISTEN 0 128 [::]:2200 [::]:* users:(("sshd",pid=812,fd=4))
LISTEN 0 511 0.0.0.0:80 0.0.0.0:* users:(("nginx",pid=900,fd=6))`
	if got := ParseSSHListeners(ss); !slices.Equal(got, []int{2200}) {
		t.Fatalf("ss: %v", got)
	}
	if got := ParseSocketListen("Listen=[::]:22 (Stream)\n"); !slices.Equal(got, []int{22}) {
		t.Fatalf("ssh.socket: %v", got)
	}
}

// TestSetupSSHUnion opens the port sshd listens on now even when its
// configuration says another (an edit not yet applied).
func TestSetupSSHUnion(t *testing.T) {
	sys := newFakeSys()
	sys.ss = `LISTEN 0 128 0.0.0.0:22 0.0.0.0:* users:(("sshd",pid=1,fd=3))`
	rec := newRecorder()
	if err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Firewall: true}); err != nil {
		t.Fatal(err)
	}
	if !sys.ran("ufw allow 2222/tcp") || !sys.ran("ufw allow 22/tcp") {
		t.Fatalf("SSH ports: %v", sys.cmds)
	}
}

// TestSetupKeepsRootDocker leaves the root Docker daemon on while it runs
// containers (apps deployed before the node existed).
func TestSetupKeepsRootDocker(t *testing.T) {
	sys := newFakeSys()
	sys.rootContainers = 3
	rec := newRecorder()
	if err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Docker: true}); err != nil {
		t.Fatal(err)
	}
	if sys.ran("systemctl disable --now docker.service") || !sys.rootDocker {
		t.Fatal("the root daemon was stopped with containers running")
	}
	if d := rec.detail[nodeproto.StepDocker]; !strings.Contains(d, "still runs 3 container(s)") || rec.states[nodeproto.StepDocker] != nodeproto.StateOK {
		t.Fatalf("detail %q", d)
	}
	// Once they are stopped, a re-run turns it off.
	sys.rootContainers = 0
	rec = newRecorder()
	_ = (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Docker: true})
	if !sys.ran("systemctl disable --now docker.service docker.socket") || !strings.Contains(rec.detail[nodeproto.StepDocker], "turned off") {
		t.Fatalf("re-run: %v %v", rec.detail, sys.cmds)
	}
}

func TestProbeSetup(t *testing.T) {
	sys := newFakeSys()
	sys.userUp, sys.docker, sys.ufwOn = true, true, true
	sys.files["/var/run/reboot-required"] = ""
	sys.files[autoUpgradesPath] = "APT::Periodic::Unattended-Upgrade \"1\";\n"
	var f nodeproto.Facts
	probeSetup(context.Background(), sys, &f)
	if !f.RebootRequired || !f.User || f.Docker != "27.3.1" || f.Firewall != "active" || !f.AutoUpgrades || !slices.Equal(f.SSHPorts, []int{2222}) {
		t.Fatalf("facts %+v", f)
	}
}

// TestSetupTunnelLingers: a node without Docker that runs a Cloudflare
// tunnel (issue #142) still gets lingering, from the user step and from a
// firewall request; without the tunnel it does not.
func TestSetupTunnelLingers(t *testing.T) {
	sys := newFakeSys()
	rec := newRecorder()
	if err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{}); err != nil {
		t.Fatal(err)
	}
	if sys.ran("loginctl") {
		t.Fatal("lingering enabled without Docker or a tunnel")
	}
	if err := (&Setup{Sys: sys, OS: debian12, Arch: "amd64", Out: rec}).Run(context.Background(), nodeproto.SetupConfig{Tunnel: true}); err != nil {
		t.Fatal(err)
	}
	if !sys.ran("loginctl enable-linger coppersmith") || !strings.Contains(rec.detail[nodeproto.StepUser], "Cloudflare tunnel") {
		t.Fatalf("tunnel: %v / %v", sys.cmds, rec.detail)
	}

	sys = newFakeSys()
	sys.userUp = true
	a := &Agent{Sys: sys, Release: func() OSRelease { return debian12 }}
	if done := a.runFirewall(context.Background(), nodeproto.SetupConfig{Tunnel: true}); done.Error != "" {
		t.Fatal(done.Error)
	}
	if !sys.ran("loginctl enable-linger coppersmith") {
		t.Fatalf("firewall request with a tunnel did not linger: %v", sys.cmds)
	}
}
