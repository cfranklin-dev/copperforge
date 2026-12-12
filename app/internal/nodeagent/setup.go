package nodeagent

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/nodeproto"
)

// Server setup (issue #126 phase 2). Copperforge sends only a SetupConfig
// (booleans and port numbers); every command here is fixed, takes no text
// from Copperforge, and checks before it changes anything, so running the
// setup again is safe.

// AppUser is the unprivileged user apps, deploy scripts and the terminal
// run as.
const AppUser = "coppersmith"

// AppHome is its home directory; apps live in AppHome/apps.
const AppHome = "/home/" + AppUser

// dockerKey is Docker's apt repository signing key (fingerprint
// 9DC8 5822 9FC7 DD38 854A E2D8 8D81 803C 0EBF CD88), embedded so nothing
// is downloaded and trusted at setup time.
//
//go:embed docker.asc
var dockerKey []byte

// Files the setup writes.
const (
	dockerKeyPath     = "/etc/apt/keyrings/docker.asc"
	dockerSourcesPath = "/etc/apt/sources.list.d/docker.sources"
	sysctlPath        = "/etc/sysctl.d/90-coppersmith.conf"
	apparmorPath      = "/etc/apparmor.d/usr.bin.rootlesskit"
	distroAppArmor    = "/etc/apparmor.d/rootlesskit"
	distroAppArmorOff = "/etc/apparmor.d/disable/rootlesskit"
	autoUpgradesPath  = "/etc/apt/apt.conf.d/20auto-upgrades"
	noRebootPath      = "/etc/apt/apt.conf.d/52coppersmith-no-reboot"
	firewallStatePath = ConfigDir + "/firewall.json"
)

// System is what the setup does to the machine; tests replace it. Every
// file it writes as root is a system file (under /etc or /proc); files in
// the coppersmith user's home are only ever touched by commands run as
// that user (runuser), never by root, because the user controls them.
type System interface {
	// Run runs a command, writing its output to log.
	Run(ctx context.Context, log io.Writer, env []string, name string, args ...string) error
	// Output runs a command and returns its standard output.
	Output(ctx context.Context, name string, args ...string) (string, error)
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	MkdirAll(path string, perm os.FileMode) error
	Exists(path string) bool
	// Remove deletes a system file; a missing file is not an error.
	Remove(path string) error
}

// OS is the real System.
type OS struct{}

// Run implements System.
func (OS) Run(ctx context.Context, log io.Writer, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}

// Output implements System.
func (OS) Output(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

// ReadFile implements System.
func (OS) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

// WriteFile implements System (atomically).
func (OS) WriteFile(path string, data []byte, perm os.FileMode) error {
	return writeFileAtomic(path, data, perm)
}

// MkdirAll implements System.
func (OS) MkdirAll(path string, perm os.FileMode) error { return os.MkdirAll(path, perm) }

// Exists implements System.
func (OS) Exists(path string) bool { _, err := os.Stat(path); return err == nil }

// Remove implements System.
func (OS) Remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Reporter receives a setup's progress.
type Reporter interface {
	io.Writer // command output and notes
	Step(step, state, detail string)
}

// Setup applies cfg. A failed user step stops it (nothing else can work
// without the user); the other steps are independent. It returns the
// first error.
type Setup struct {
	Sys  System
	OS   OSRelease
	Arch string // dpkg architecture: amd64 or arm64
	Out  Reporter
	// WaitBus is how long to wait for the user's systemd session after
	// enabling lingering (tests: 0).
	WaitBus time.Duration

	aptUpdated bool
	uid, gid   int
}

// Run runs every step.
func (s *Setup) Run(ctx context.Context, cfg nodeproto.SetupConfig) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if !s.OS.Supported() {
		return fmt.Errorf("unsupported system %q: only Debian and Ubuntu are set up", s.OS.PrettyName)
	}
	var errs []error
	step := func(name string, fn func() (string, error)) bool {
		s.Out.Step(name, nodeproto.StateRunning, "")
		fmt.Fprintf(s.Out, "\n== %s\n", name)
		detail, err := fn()
		switch {
		case err != nil:
			s.Out.Step(name, nodeproto.StateFailed, err.Error())
			fmt.Fprintf(s.Out, "!! %s failed: %v\n", name, err)
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			return false
		case strings.HasPrefix(detail, "skipped:"):
			s.Out.Step(name, nodeproto.StateSkipped, strings.TrimSpace(strings.TrimPrefix(detail, "skipped:")))
		default:
			s.Out.Step(name, nodeproto.StateOK, detail)
		}
		return true
	}
	if !step(nodeproto.StepUser, func() (string, error) {
		detail, err := s.user(ctx)
		if err == nil && cfg.Tunnel {
			if err = s.linger(ctx); err == nil {
				detail += "; user session kept running for the Cloudflare tunnel"
			}
		}
		return detail, err
	}) {
		for _, n := range nodeproto.SetupSteps[1:] {
			s.Out.Step(n, nodeproto.StateSkipped, "the coppersmith user could not be set up")
		}
		return errors.Join(errs...)
	}
	step(nodeproto.StepDocker, func() (string, error) { return s.docker(ctx, cfg.Docker) })
	step(nodeproto.StepFirewall, func() (string, error) { return s.firewall(ctx, cfg) })
	step(nodeproto.StepUpgrades, func() (string, error) { return s.upgrades(ctx, cfg.AutoUpgrades) })
	return errors.Join(errs...)
}

var aptEnv = []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=a"}

func (s *Setup) aptInstall(ctx context.Context, pkgs ...string) error {
	missing := false
	for _, p := range pkgs {
		out, err := s.Sys.Output(ctx, "dpkg-query", "-W", "-f=${Status}", p)
		if err != nil || !strings.Contains(out, "install ok installed") {
			missing = true
			break
		}
	}
	if !missing {
		return nil // already installed: no apt-get update, so re-runs are quick
	}
	if !s.aptUpdated {
		// Finish an install a previous, interrupted setup left half done.
		if err := s.Sys.Run(ctx, s.Out, aptEnv, "dpkg", "--configure", "-a"); err != nil {
			return fmt.Errorf("dpkg --configure -a: %w", err)
		}
		if err := s.Sys.Run(ctx, s.Out, aptEnv, "apt-get", "-o", "DPkg::Lock::Timeout=300", "update"); err != nil {
			return fmt.Errorf("apt-get update: %w", err)
		}
		s.aptUpdated = true
	}
	args := append([]string{"-o", "DPkg::Lock::Timeout=300", "install", "-y"}, pkgs...)
	if err := s.Sys.Run(ctx, s.Out, aptEnv, "apt-get", args...); err != nil {
		return fmt.Errorf("apt-get install %s: %w", strings.Join(pkgs, " "), err)
	}
	return nil
}

// user creates the coppersmith user (no password; it is reached through
// the agent), its subordinate ID ranges for rootless containers, and
// ~/apps.
func (s *Setup) user(ctx context.Context) (string, error) {
	created := false
	if _, err := s.Sys.Output(ctx, "id", "-u", AppUser); err != nil {
		if err := s.Sys.Run(ctx, s.Out, nil, "useradd", "--create-home", "--shell", "/bin/bash", "--user-group", AppUser); err != nil {
			return "", fmt.Errorf("useradd: %w", err)
		}
		created = true
	}
	var err error
	if s.uid, err = s.idOf(ctx, "-u"); err != nil {
		return "", err
	}
	if s.gid, err = s.idOf(ctx, "-g"); err != nil {
		return "", err
	}
	for _, f := range []string{"/etc/subuid", "/etc/subgid"} {
		if err := s.ensureSubIDs(f); err != nil {
			return "", err
		}
	}
	// Log reader groups (phase 4): logs are tailed as coppersmith, which
	// may read system logs and the journal but no other root-only file.
	for _, g := range []string{"adm", "systemd-journal"} {
		if _, err := s.Sys.Output(ctx, "getent", "group", g); err != nil {
			fmt.Fprintf(s.Out, "no %s group here; skipped\n", g)
			continue
		}
		if err := s.Sys.Run(ctx, s.Out, nil, "usermod", "-aG", g, AppUser); err != nil {
			return "", fmt.Errorf("add coppersmith to %s: %w", g, err)
		}
	}
	// As coppersmith, never as root: the user controls its home, and root
	// following a symlink planted there could change any file.
	if err := s.Sys.Run(ctx, s.Out, nil, "runuser", "-u", AppUser, "--", "mkdir", "-p", "-m", "0750", AppHome+"/apps"); err != nil {
		return "", fmt.Errorf("create ~/apps: %w", err)
	}
	if created {
		return "created user " + AppUser, nil
	}
	return "user " + AppUser + " exists", nil
}

// linger keeps coppersmith's systemd user session running without a
// login (rootless Docker and the Cloudflare tunnel's user service need it)
// and waits for its bus.
func (s *Setup) linger(ctx context.Context) error {
	if s.uid == 0 {
		uid, err := s.idOf(ctx, "-u")
		if err != nil {
			return err
		}
		s.uid = uid
	}
	if err := s.Sys.Run(ctx, s.Out, nil, "loginctl", "enable-linger", AppUser); err != nil {
		return fmt.Errorf("loginctl enable-linger: %w", err)
	}
	bus := "/run/user/" + strconv.Itoa(s.uid) + "/bus"
	for deadline := time.Now().Add(s.WaitBus); !s.Sys.Exists(bus) && time.Now().Before(deadline); {
		time.Sleep(500 * time.Millisecond)
	}
	if !s.Sys.Exists(bus) {
		return fmt.Errorf("the coppersmith user's systemd session did not start (%s is missing)", bus)
	}
	return nil
}

func (s *Setup) idOf(ctx context.Context, flag string) (int, error) {
	out, err := s.Sys.Output(ctx, "id", flag, AppUser)
	if err != nil {
		return 0, fmt.Errorf("id %s %s: %w", flag, AppUser, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("unexpected id output %q", out)
	}
	return n, nil
}

// SubIDRange is the number of subordinate IDs the user gets.
const SubIDRange = 65536

// ensureSubIDs gives the user a range in /etc/subuid or /etc/subgid
// (useradd usually did) after every existing range.
func (s *Setup) ensureSubIDs(path string) error {
	b, err := s.Sys.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	next := 100000
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(strings.TrimSpace(line), ":")
		if len(f) != 3 {
			continue
		}
		if f[0] == AppUser {
			return nil
		}
		start, err1 := strconv.Atoi(f[1])
		n, err2 := strconv.Atoi(f[2])
		if err1 == nil && err2 == nil && start+n > next {
			next = start + n
		}
	}
	out := string(b)
	if out != "" && !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	out += fmt.Sprintf("%s:%d:%d\n", AppUser, next, SubIDRange)
	fmt.Fprintf(s.Out, "added %s:%d:%d to %s\n", AppUser, next, SubIDRange, path)
	return s.Sys.WriteFile(path, []byte(out), 0o644)
}

// aptDistro returns Docker's repository name and suite for this system.
func (s *Setup) aptDistro() (distro, suite string) {
	r := s.OS
	if r.ID == "ubuntu" || (r.ID != "debian" && strings.Contains(" "+r.IDLike+" ", " ubuntu ")) {
		if r.UbuntuCodename != "" {
			return "ubuntu", r.UbuntuCodename
		}
		return "ubuntu", r.VersionCodename
	}
	return "debian", r.VersionCodename
}

func (s *Setup) userEnv() []string {
	run := "/run/user/" + strconv.Itoa(s.uid)
	return []string{"HOME=" + AppHome, "XDG_RUNTIME_DIR=" + run, "DBUS_SESSION_BUS_ADDRESS=unix:path=" + run + "/bus",
		"DOCKER_HOST=unix://" + run + "/docker.sock"}
}

// asUser returns the runuser arguments that run a command as coppersmith
// with its session environment.
func (s *Setup) asUser(cmd ...string) []string {
	return append(append([]string{"-u", AppUser, "--", "env"}, s.userEnv()...), cmd...)
}

// dockerRunning returns the rootless Docker server version, "" if none.
func (s *Setup) dockerRunning(ctx context.Context) string {
	out, err := s.Sys.Output(ctx, "runuser", s.asUser("docker", "info", "--format", "{{.ServerVersion}} {{.SecurityOptions}}")...)
	if err != nil || !strings.Contains(out, "rootless") {
		return ""
	}
	v, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	return v
}

// docker installs Docker from Docker's apt repository and sets up the
// rootless daemon for coppersmith. The system-wide (root) daemon is turned
// off, unless it still runs containers: those are left alone and the
// step says so. Turning Docker off for a node removes nothing.
func (s *Setup) docker(ctx context.Context, on bool) (string, error) {
	if !on {
		return "skipped: Docker is off for this node (nothing was removed)", nil
	}
	v := s.dockerRunning(ctx)
	if v == "" {
		var err error
		if v, err = s.installRootless(ctx); err != nil {
			return "", err
		}
	}
	return "rootless Docker " + v + " is running" + s.rootDaemon(ctx), nil
}

// rootDaemon turns the root Docker daemon off unless it runs containers
// (apps deployed before the node existed), and describes what it did.
func (s *Setup) rootDaemon(ctx context.Context) string {
	if out, err := s.Sys.Output(ctx, "systemctl", "is-active", "docker.service"); err != nil || strings.TrimSpace(out) != "active" {
		return ""
	}
	out, err := s.Sys.Output(ctx, "docker", "-H", "unix:///var/run/docker.sock", "ps", "-q")
	if err != nil {
		return "; the root Docker daemon was left on (its containers could not be listed)"
	}
	if n := len(strings.Fields(out)); n > 0 {
		return fmt.Sprintf("; the root Docker daemon still runs %d container(s) and was left on: stop them, then Re-run setup to turn it off", n)
	}
	if err := s.Sys.Run(ctx, s.Out, nil, "systemctl", "disable", "--now", "docker.service", "docker.socket"); err != nil {
		return "; the root Docker daemon could not be turned off: " + err.Error()
	}
	return "; the root Docker daemon was turned off"
}

// installRootless installs Docker and runs the rootless setup tool for
// coppersmith; it returns the running version.
func (s *Setup) installRootless(ctx context.Context) (string, error) {
	if err := s.installDockerPackages(ctx); err != nil {
		return "", err
	}
	return s.setupRootless(ctx)
}

// installDockerPackages adds Docker's apt repository with the embedded key
// and installs Docker with its rootless extras.
func (s *Setup) installDockerPackages(ctx context.Context) error {
	if err := s.aptInstall(ctx, "ca-certificates", "uidmap", "dbus-user-session", "slirp4netns", "fuse-overlayfs", "iptables"); err != nil {
		return err
	}
	distro, suite := s.aptDistro()
	if suite == "" {
		return errors.New("cannot tell the distribution's codename (VERSION_CODENAME in /etc/os-release)")
	}
	if err := s.Sys.MkdirAll("/etc/apt/keyrings", 0o755); err != nil {
		return err
	}
	if err := s.Sys.WriteFile(dockerKeyPath, dockerKey, 0o644); err != nil {
		return err
	}
	sources := fmt.Sprintf("Types: deb\nURIs: https://download.docker.com/linux/%s\nSuites: %s\nComponents: stable\nArchitectures: %s\nSigned-By: %s\n",
		distro, suite, s.Arch, dockerKeyPath)
	if old, err := s.Sys.ReadFile(dockerSourcesPath); err != nil || string(old) != sources {
		if err := s.Sys.WriteFile(dockerSourcesPath, []byte(sources), 0o644); err != nil {
			return err
		}
		s.aptUpdated = false // the new repository must be read
	}
	if err := s.aptInstall(ctx, "docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin", "docker-ce-rootless-extras"); err != nil {
		return err
	}
	return nil
}

// setupRootless sets the rootless daemon up for coppersmith once Docker is
// installed; it returns the running version.
func (s *Setup) setupRootless(ctx context.Context) (string, error) {
	if err := s.Sys.WriteFile(sysctlPath, []byte("# Copperforge (issue #126): rootless containers may publish ports 80 and up.\nnet.ipv4.ip_unprivileged_port_start=80\n"), 0o644); err != nil {
		return "", err
	}
	// Only this file: `sysctl --system` fails on unrelated settings a
	// container-based VPS cannot change.
	if err := s.Sys.Run(ctx, s.Out, nil, "sysctl", "-p", sysctlPath); err != nil {
		return "", fmt.Errorf("sysctl: %w", err)
	}
	// Ubuntu 24.04 and later confine unprivileged user namespaces with
	// AppArmor; rootlesskit needs a profile that allows them.
	if b, err := s.Sys.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil && strings.TrimSpace(string(b)) == "1" {
		if err := s.rootlesskitAppArmor(ctx); err != nil {
			return "", err
		}
	}
	if err := s.linger(ctx); err != nil {
		return "", err
	}
	if err := s.Sys.Run(ctx, s.Out, nil, "runuser", s.asUser("dockerd-rootless-setuptool.sh", "install")...); err != nil {
		return "", fmt.Errorf("dockerd-rootless-setuptool.sh install: %w", err)
	}
	if err := s.ensureBashrc(ctx); err != nil {
		return "", err
	}
	v := s.dockerRunning(ctx)
	if v == "" {
		return "", errors.New("rootless Docker was installed but does not answer `docker info` as coppersmith")
	}
	return v, nil
}

// rootlesskitAppArmor lets rootlesskit create user namespaces. Ubuntu's
// apparmor package ships such a profile (/etc/apparmor.d/rootlesskit);
// when it is there and not disabled, it is (re)loaded and the setup's own
// profile is unloaded and removed, because two profiles attaching
// /usr/bin/rootlesskit conflict and then neither applies (rootlesskit
// fails with "fork/exec /proc/self/exe: permission denied"). Otherwise
// the setup writes and loads its own.
func (s *Setup) rootlesskitAppArmor(ctx context.Context) error {
	if !s.Sys.Exists(distroAppArmor) || s.Sys.Exists(distroAppArmorOff) {
		if err := s.Sys.WriteFile(apparmorPath, []byte(rootlesskitProfile), 0o644); err != nil {
			return err
		}
		if err := s.Sys.Run(ctx, s.Out, nil, "apparmor_parser", "-r", apparmorPath); err != nil {
			return fmt.Errorf("load the rootlesskit AppArmor profile: %w", err)
		}
		return nil
	}
	if s.Sys.Exists(apparmorPath) {
		// Unload it while the file still names it; an error means it
		// was not loaded.
		_ = s.Sys.Run(ctx, s.Out, nil, "apparmor_parser", "-R", apparmorPath)
		if err := s.Sys.Remove(apparmorPath); err != nil {
			return err
		}
		fmt.Fprintf(s.Out, "Removed %s: it conflicted with the distribution's rootlesskit profile\n", apparmorPath)
	}
	if err := s.Sys.Run(ctx, s.Out, nil, "apparmor_parser", "-r", distroAppArmor); err != nil {
		return fmt.Errorf("load the distribution's rootlesskit AppArmor profile: %w", err)
	}
	return nil
}

// rootlesskitProfile is the setup's AppArmor profile for rootlesskit, used
// when the distribution ships none.
const rootlesskitProfile = "abi <abi/4.0>,\ninclude <tunables/global>\n\n\"/usr/bin/rootlesskit\" flags=(unconfined) {\n  userns,\n\n  include if exists <local/usr.bin.rootlesskit>\n}\n"

// bashrcScript appends the DOCKER_HOST line ($1) to coppersmith's
// .bashrc unless it is there. It runs as coppersmith (see ensureBashrc).
const bashrcScript = `f=` + AppHome + `/.bashrc
grep -qxF "$1" "$f" 2>/dev/null && exit 0
printf '\n# Copperforge: rootless Docker\n%s\n' "$1" >> "$f"`

// ensureBashrc points coppersmith's shells at the rootless daemon. It runs
// as coppersmith: root must never read or write files in the user's home,
// where a symlink could point anywhere.
func (s *Setup) ensureBashrc(ctx context.Context) error {
	line := "export DOCKER_HOST=unix:///run/user/" + strconv.Itoa(s.uid) + "/docker.sock"
	if err := s.Sys.Run(ctx, s.Out, nil, "runuser", "-u", AppUser, "--", "sh", "-c", bashrcScript, "sh", line); err != nil {
		return fmt.Errorf("update ~/.bashrc: %w", err)
	}
	return nil
}

// ParseSSHDPorts returns the ports in `sshd -T` output.
func ParseSSHDPorts(out string) []int {
	var ports []int
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && f[0] == "port" {
			ports = addPort(ports, f[1])
		}
	}
	return ports
}

// ParseSSHListeners returns the ports sshd (or systemd, for a
// socket-activated ssh.socket) listens on, from `ss -Hltnp`.
func ParseSSHListeners(out string) []int {
	var ports []int
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, `"sshd"`) && !strings.Contains(line, `"sshd-session"`) {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		local := f[3] // State Recv-Q Send-Q Local:Port Peer:Port Process
		if k := strings.LastIndexByte(local, ':'); k >= 0 {
			ports = addPort(ports, local[k+1:])
		}
	}
	return ports
}

// ParseSocketListen returns the ports of `systemctl show ssh.socket -p
// Listen` ("Listen=[::]:22 (Stream)").
func ParseSocketListen(out string) []int {
	var ports []int
	for _, f := range strings.Fields(strings.ReplaceAll(out, "Listen=", " ")) {
		if k := strings.LastIndexByte(f, ':'); k >= 0 {
			ports = addPort(ports, f[k+1:])
		}
	}
	return ports
}

func addPort(ports []int, s string) []int {
	p, err := strconv.Atoi(s)
	if err == nil && p > 0 && p < 65536 && !slices.Contains(ports, p) {
		ports = append(ports, p)
	}
	return ports
}

// sshPorts is every port SSH may be reached on: sshd's configuration, the
// sockets sshd listens on now (a config edit not yet applied), and
// ssh.socket for socket activation.
func (s *Setup) sshPorts(ctx context.Context) []int {
	var ports []int
	if out, err := s.Sys.Output(ctx, "sshd", "-T"); err == nil {
		ports = ParseSSHDPorts(out)
	}
	if out, err := s.Sys.Output(ctx, "ss", "-Hltnp"); err == nil {
		for _, p := range ParseSSHListeners(out) {
			ports = addPort(ports, strconv.Itoa(p))
		}
	}
	if out, err := s.Sys.Output(ctx, "systemctl", "show", "ssh.socket", "-p", "Listen"); err == nil {
		for _, p := range ParseSocketListen(out) {
			ports = addPort(ports, strconv.Itoa(p))
		}
	}
	return ports
}

// firewallState is what the setup opened last time, so rules that were
// removed from the settings are closed again. SSH ports are kept apart and
// never closed.
type firewallState struct {
	Rules []string `json:"rules"`
	SSH   []int    `json:"ssh"`
}

// firewall turns ufw on with SSH, 80, 443 and the extra ports, or turns it
// off (rules are kept). SSH is allowed before anything else and ufw is
// never enabled without an SSH port.
func (s *Setup) firewall(ctx context.Context, cfg nodeproto.SetupConfig) (string, error) {
	if !cfg.Firewall {
		out, err := s.Sys.Output(ctx, "ufw", "status")
		if err != nil || !strings.Contains(out, "Status: active") {
			return "skipped: the firewall is off for this node", nil
		}
		if err := s.Sys.Run(ctx, s.Out, nil, "ufw", "disable"); err != nil {
			return "", fmt.Errorf("ufw disable: %w", err)
		}
		return "ufw disabled (its rules are kept)", nil
	}
	if err := s.aptInstall(ctx, "ufw"); err != nil {
		return "", err
	}
	ssh := s.sshPorts(ctx)
	if len(ssh) == 0 {
		return "", errors.New("could not find the SSH port (sshd -T, ss, ssh.socket); the firewall was not changed")
	}
	var prev firewallState
	if b, err := s.Sys.ReadFile(firewallStatePath); err == nil {
		_ = json.Unmarshal(b, &prev)
	}
	// SSH first, so an active firewall never blocks it, even if a later
	// command fails.
	sshRules := []string{}
	for _, p := range ssh {
		sshRules = append(sshRules, strconv.Itoa(p)+"/tcp")
	}
	want := []string{"80/tcp", "443/tcp"}
	for _, p := range cfg.ExtraPorts {
		if r := p.Rule(); !slices.Contains(want, r) && !slices.Contains(sshRules, r) {
			want = append(want, r)
		}
	}
	for _, r := range append(append([]string{}, sshRules...), want...) {
		if err := s.Sys.Run(ctx, s.Out, nil, "ufw", "allow", r); err != nil {
			return "", fmt.Errorf("ufw allow %s: %w", r, err)
		}
	}
	keepSSH := append(append([]int{}, ssh...), prev.SSH...)
	for _, r := range prev.Rules {
		if slices.Contains(want, r) || slices.Contains(sshRules, r) {
			continue
		}
		if n, err := strconv.Atoi(strings.TrimSuffix(r, "/tcp")); err == nil && slices.Contains(keepSSH, n) {
			continue // never close an SSH port
		}
		_ = s.Sys.Run(ctx, s.Out, nil, "ufw", "delete", "allow", r)
	}
	for _, args := range [][]string{{"default", "deny", "incoming"}, {"default", "allow", "outgoing"}} {
		if err := s.Sys.Run(ctx, s.Out, nil, "ufw", args...); err != nil {
			return "", fmt.Errorf("ufw %s: %w", strings.Join(args, " "), err)
		}
	}
	if err := s.Sys.Run(ctx, s.Out, nil, "ufw", "--force", "enable"); err != nil {
		return "", fmt.Errorf("ufw enable: %w", err)
	}
	b, _ := json.Marshal(firewallState{Rules: want, SSH: ssh})
	if err := s.Sys.WriteFile(firewallStatePath, b, 0o600); err != nil {
		return "", err
	}
	return "ufw on: SSH " + strings.Join(sshRules, ", ") + "; " + strings.Join(want, ", "), nil
}

// upgrades turns unattended security upgrades on or off. The system never
// reboots by itself; Info shows when a reboot is needed.
func (s *Setup) upgrades(ctx context.Context, on bool) (string, error) {
	if !on {
		if !s.Sys.Exists(autoUpgradesPath) {
			return "skipped: unattended upgrades are off for this node", nil
		}
		off := "APT::Periodic::Update-Package-Lists \"0\";\nAPT::Periodic::Unattended-Upgrade \"0\";\n"
		if err := s.Sys.WriteFile(autoUpgradesPath, []byte(off), 0o644); err != nil {
			return "", err
		}
		return "unattended upgrades turned off", nil
	}
	if err := s.aptInstall(ctx, "unattended-upgrades"); err != nil {
		return "", err
	}
	conf := "APT::Periodic::Update-Package-Lists \"1\";\nAPT::Periodic::Unattended-Upgrade \"1\";\n"
	if err := s.Sys.WriteFile(autoUpgradesPath, []byte(conf), 0o644); err != nil {
		return "", err
	}
	noReboot := "// Copperforge (issue #126): never reboot automatically; the node's Info tab shows when a reboot is needed.\nUnattended-Upgrade::Automatic-Reboot \"false\";\n"
	if err := s.Sys.WriteFile(noRebootPath, []byte(noReboot), 0o644); err != nil {
		return "", err
	}
	return "security upgrades install daily; no automatic reboot", nil
}
