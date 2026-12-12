package deploy

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"copperforge/internal/nodeproto"
)

func TestTunnelInstallExec(t *testing.T) {
	tok := "eyJhIjoiMDEyMzQ1Njc4OWFiY2RlZiIsInQiOiI2ZjJjIiwicyI6InNlY3JldD8/In0="
	req, err := TunnelInstallExec("tunnel-install-1", "amd64", tok)
	if err != nil {
		t.Fatal(err)
	}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(req.Script, "eyJ") || strings.Contains(strings.Join(req.Args, " "), "eyJ") {
		t.Fatal("the token is in the script or the arguments")
	}
	found := false
	for _, v := range req.Env {
		if v == "COPPERFORGE_TUNNEL_TOKEN="+strings.TrimRight(tok, "=") {
			found = true
		}
	}
	if !found {
		t.Fatalf("token env missing: %v", req.Env)
	}
	if !strings.Contains(req.Script, "sha256sum -c") || !strings.Contains(req.Script, "--token-file") || strings.Contains(req.Script, "TUNNEL_TOKEN=") {
		t.Fatal("script does not check the checksum or passes the token another way")
	}
	if _, err := TunnelInstallExec("tunnel-install-1", "riscv64", tok); err == nil {
		t.Fatal("unknown architecture accepted")
	}
	if _, err := TunnelInstallExec("tunnel-install-1", "amd64", "bad token with spaces"); err == nil || strings.Contains(err.Error(), "spaces") {
		t.Fatalf("bad token: %v", err)
	}
	if err := TunnelRemoveExec("tunnel-remove-1").Validate(); err != nil {
		t.Fatal(err)
	}
	if v := InstalledVersion("Downloading\nversion=2026.11.2\n"); v != "2026.11.2" {
		t.Fatalf("version = %q", v)
	}
}

// TestTunnelScriptsRun runs the install and remove scripts for real with
// sh, against stub curl, systemctl and cloudflared binaries and a fake
// user bus, the way the agent runs app execs (sh -e -s, env only).
func TestTunnelScriptsRun(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("no sha256sum")
	}
	home, stubs, run := t.TempDir(), t.TempDir(), t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(run, "bus"))
	if err != nil {
		t.Skip("no unix sockets: ", err)
	}
	defer ln.Close()
	binary := "#!/bin/sh\necho \"cloudflared version 2026.11.2 (built today)\"\n"
	sum := sha256.Sum256([]byte(binary))
	calls := filepath.Join(home, "calls")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// curl -fsSL --proto =https -o <file> <url>
	payload := filepath.Join(stubs, "payload")
	if err := os.WriteFile(payload, []byte(binary), 0o644); err != nil {
		t.Fatal(err)
	}
	stub("curl", "echo \"curl $*\" >> "+calls+"\ncp "+payload+" \"$5\"\n")
	stub("systemctl", "echo \"systemctl $*\" >> "+calls+"\n")
	runScript := func(req nodeproto.AppExec, sumHex string) (string, error) {
		cmd := exec.Command("sh", "-e", "-s")
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "XDG_RUNTIME_DIR=" + run, "PATH=" + stubs + ":/usr/bin:/bin"}
		for _, v := range req.Env {
			if strings.HasPrefix(v, "COPPERFORGE_CF_SUM=") && sumHex != "" {
				v = "COPPERFORGE_CF_SUM=" + sumHex
			}
			cmd.Env = append(cmd.Env, v)
		}
		cmd.Stdin = strings.NewReader(req.Script)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	full := base64.StdEncoding.EncodeToString([]byte(`{"a":"0123","t":"6f2c","s":"secret!"}`))
	if !strings.HasSuffix(full, "=") {
		t.Fatalf("test token %q needs padding", full)
	}
	tok := strings.TrimRight(full, "=")
	req, err := TunnelInstallExec("tunnel-install-1", "amd64", full)
	if err != nil {
		t.Fatal(err)
	}

	// A download that does not match the pinned checksum is refused.
	if out, err := runScript(req, ""); err == nil || !strings.Contains(out, "does not match") {
		t.Fatalf("wrong checksum: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local/bin/cloudflared")); err == nil {
		t.Fatal("an unchecked binary was installed")
	}

	out, err := runScript(req, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	if InstalledVersion(out) != CloudflaredVersion || strings.Contains(out, tok) {
		t.Fatalf("output:\n%s", out)
	}
	st, err := os.Stat(filepath.Join(home, ".config/cloudflared/copperforge.token"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v %v", st, err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".config/cloudflared/copperforge.token")); string(b) != full+"\n" {
		t.Fatalf("token file holds %q (padding not restored?)", b)
	}
	unit, _ := os.ReadFile(filepath.Join(home, ".config/systemd/user", TunnelService))
	if !strings.Contains(string(unit), "--token-file %h/.config/cloudflared/copperforge.token") || strings.Contains(string(unit), tok) {
		t.Fatalf("unit:\n%s", unit)
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "releases/download/"+CloudflaredVersion+"/cloudflared-linux-amd64") ||
		!strings.Contains(string(log), "systemctl --user restart "+TunnelService) || strings.Contains(string(log), tok) {
		t.Fatalf("calls:\n%s", log)
	}

	// A second run finds the right version and downloads nothing.
	_ = os.Remove(calls)
	if out, err := runScript(req, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("reinstall: %v\n%s", err, out)
	}
	if log, _ := os.ReadFile(calls); strings.Contains(string(log), "curl") {
		t.Fatalf("downloaded again:\n%s", log)
	}

	if out, err := runScript(TunnelRemoveExec("tunnel-remove-1"), ""); err != nil {
		t.Fatalf("remove: %v\n%s", err, out)
	}
	for _, p := range []string{".local/bin/cloudflared", ".config/cloudflared/copperforge.token", ".config/systemd/user/" + TunnelService} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			t.Errorf("%s left after removal", p)
		}
	}

	// Without the user session (lingering off) the install says why.
	ln.Close()
	_ = os.Remove(filepath.Join(run, "bus"))
	if out, err := runScript(req, hex.EncodeToString(sum[:])); err == nil || !strings.Contains(out, "lingering is off") {
		t.Fatalf("no bus: %v\n%s", err, out)
	}
}
