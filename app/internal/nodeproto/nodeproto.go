// Package nodeproto is the protocol between Copperforge and the coppersmith
// node agent (issue #126). It is shared by both sides and imports nothing
// outside the standard library, so the agent binary stays small.
//
// A node enrolls once over HTTPS with a single-use join token and its
// ed25519 public key (EnrollRequest). After an administrator approves it,
// the agent keeps one outbound WebSocket open to Copperforge
// (ConnectPath). The key is the node's only credential: on every connect
// the server sends a random challenge and the agent signs it (AuthMessage);
// self-updates download the binary with a signed request (DownloadMessage).
// Copperforge stores public keys only, never a secret of the node.
package nodeproto

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Paths on the Copperforge server the agent uses (relative to its URL).
const (
	InstallPath  = "/agent/install.sh"
	EnrollPath   = "/agent/enroll"
	ConnectPath  = "/agent/connect"
	DownloadPath = "/agent/download/" // + arch
)

// Request headers of a signed download (self-update).
const (
	HeaderNode = "X-Coppersmith-Node"
	HeaderTime = "X-Coppersmith-Time"
	HeaderSig  = "X-Coppersmith-Signature"
	// HeaderSHA256 carries the hex SHA-256 of a served binary.
	HeaderSHA256 = "X-Coppersmith-Sha256"
	// HeaderVersion carries the version of a served binary (issue #145:
	// `coppersmith update` compares it with its own).
	HeaderVersion = "X-Coppersmith-Version"
	// HeaderBusy is "1" on a signed download while the node runs a setup,
	// a deployment or an app exec, so `coppersmith update` can refuse to
	// restart the agent in the middle of one.
	HeaderBusy = "X-Coppersmith-Busy"
)

// Arches are the architectures agent binaries are built for.
var Arches = []string{"amd64", "arm64"}

// ValidArch reports whether a is a supported architecture.
func ValidArch(a string) bool { return a == "amd64" || a == "arm64" }

// BinaryName is the file name of the agent binary for an architecture.
func BinaryName(arch string) string { return "coppersmith-linux-" + arch }

// MaxSkew is how far a signed download's timestamp may be from the
// server's clock.
const MaxSkew = 5 * time.Minute

// Message types. "S→A" are sent by the server, "A→S" by the agent.
const (
	TypeChallenge = "challenge" // S→A: Challenge, first message of a connection
	TypeHello     = "hello"     // A→S: Hello, the signed answer
	TypeWelcome   = "welcome"   // S→A: Welcome, the node is approved
	TypePending   = "pending"   // S→A: waiting for approval; the server closes, the agent retries
	TypeRevoked   = "revoked"   // S→A: unknown, rejected or deleted node; the agent stops
	TypeFacts     = "facts"     // A→S: Facts; S→A (no data): send them now
	TypeUpdate    = "update"    // S→A: Update, replace the binary and restart
	TypeUninstall = "uninstall" // S→A: remove the agent (the node was deleted)
	TypeError     = "error"     // either way: Error

	// Server setup (issue #126 phase 2): the server sends the node's
	// settings; the agent applies them with fixed, idempotent steps and
	// reports progress.
	TypeSetup     = "setup"      // S→A: SetupRequest
	TypeSetupLog  = "setup_log"  // A→S: SetupLog, output of the running step
	TypeSetupStep = "setup_step" // A→S: SetupStep, a step changed state
	TypeSetupDone = "setup_done" // A→S: SetupDone, the setup ended

	// Shells (issue #126 phase 3): an interactive terminal on the node,
	// always as the unprivileged coppersmith user, tied to the connection.
	TypeShellOpen   = "shell_open"   // S→A: ShellOpen
	TypeShellInput  = "shell_input"  // S→A: ShellData, keystrokes
	TypeShellResize = "shell_resize" // S→A: ShellResize
	TypeShellClose  = "shell_close"  // S→A: ShellClose
	TypeShellOutput = "shell_output" // A→S: ShellData, terminal output
	TypeShellExit   = "shell_exit"   // A→S: ShellExit, the shell ended
)

// MaxShells is how many shells a node runs at once.
const MaxShells = 3

// MaxShellChunk caps one shell_input or shell_output message.
const MaxShellChunk = 64 << 10

var shellIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// ValidShellID reports whether id can name a shell.
func ValidShellID(id string) bool { return shellIDRe.MatchString(id) }

// ShellOpen starts a shell with a terminal size.
type ShellOpen struct {
	ID   string `json:"id"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// ShellData carries terminal bytes (base64 in JSON).
type ShellData struct {
	ID   string `json:"id"`
	Data []byte `json:"data"`
}

// ShellResize changes a shell's terminal size.
type ShellResize struct {
	ID   string `json:"id"`
	Cols int    `json:"cols"`
	Rows int    `json:"rows"`
}

// ShellClose ends a shell.
type ShellClose struct {
	ID string `json:"id"`
}

// ShellExit reports that a shell ended.
type ShellExit struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// ClampSize bounds a terminal size to something sane.
func ClampSize(cols, rows int) (int, int) {
	return min(max(cols, 10), 500), min(max(rows, 3), 200)
}

// Setup steps, in the order the agent runs them.
const (
	StepUser     = "user"     // the coppersmith user, its subordinate IDs and ~/apps
	StepDocker   = "docker"   // rootless Docker for coppersmith
	StepFirewall = "firewall" // ufw: SSH, 80, 443 and the extra ports
	StepUpgrades = "upgrades" // unattended security upgrades, no automatic reboot
)

// SetupSteps lists the steps in order.
var SetupSteps = []string{StepUser, StepDocker, StepFirewall, StepUpgrades}

// Step states.
const (
	StateRunning = "running"
	StateOK      = "ok"
	StateSkipped = "skipped"
	StateFailed  = "failed"
)

// MaxExtraPorts bounds a node's extra firewall ports.
const MaxExtraPorts = 32

// FirewallPort is a port the firewall opens.
type FirewallPort struct {
	Port  int    `json:"port"`
	Proto string `json:"proto"` // "tcp" or "udp"
}

// Rule is the port in ufw's syntax, e.g. "9000/udp".
func (p FirewallPort) Rule() string { return strconv.Itoa(p.Port) + "/" + p.Proto }

var portRe = regexp.MustCompile(`^([0-9]{1,5})(?:/(tcp|udp))?$`)

// ParsePorts reads a list of ports like "8080, 9000/udp" (TCP when no
// protocol is given). It validates the result like SetupConfig.Validate.
func ParsePorts(s string) ([]FirewallPort, error) {
	var out []FirewallPort
	for _, f := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' }) {
		m := portRe.FindStringSubmatch(f)
		if m == nil {
			return nil, fmt.Errorf("%q is not a port (use 8080 or 9000/udp)", f)
		}
		n, _ := strconv.Atoi(m[1])
		proto := m[2]
		if proto == "" {
			proto = "tcp"
		}
		out = append(out, FirewallPort{Port: n, Proto: proto})
	}
	return out, SetupConfig{ExtraPorts: out}.Validate()
}

// FormatPorts writes ports back in ParsePorts' syntax ("8080, 9000/udp").
func FormatPorts(ports []FirewallPort) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = strconv.Itoa(p.Port)
		if p.Proto == "udp" {
			parts[i] = p.Rule()
		}
	}
	return strings.Join(parts, ", ")
}

// SetupConfig is what the agent sets up. It holds only booleans and port
// numbers: nothing in it reaches a shell as text.
type SetupConfig struct {
	Docker       bool           `json:"docker"`
	Firewall     bool           `json:"firewall"`
	ExtraPorts   []FirewallPort `json:"extra_ports,omitempty"` // opened besides SSH, 80/tcp and 443/tcp
	AutoUpgrades bool           `json:"auto_upgrades"`
	// Tunnel (issue #142): the node runs a Cloudflare tunnel, a systemd
	// user service of coppersmith, so the user step (and a firewall
	// request) keep coppersmith's user session running (lingering).
	Tunnel bool `json:"tunnel,omitempty"`
}

// Validate checks the ports.
func (c SetupConfig) Validate() error {
	if len(c.ExtraPorts) > MaxExtraPorts {
		return fmt.Errorf("at most %d extra ports", MaxExtraPorts)
	}
	seen := map[FirewallPort]bool{}
	for _, p := range c.ExtraPorts {
		if p.Port < 1 || p.Port > 65535 {
			return fmt.Errorf("port %d is out of range", p.Port)
		}
		if p.Proto != "tcp" && p.Proto != "udp" {
			return fmt.Errorf("port %d: protocol must be tcp or udp", p.Port)
		}
		if seen[p] {
			return fmt.Errorf("port %s is listed twice", p.Rule())
		}
		seen[p] = true
	}
	return nil
}

// ValidState reports whether s is a step state an agent may report.
func ValidState(s string) bool {
	return s == StateRunning || s == StateOK || s == StateSkipped || s == StateFailed
}

// SetupRequest asks the agent to apply a configuration.
type SetupRequest struct {
	ID     string      `json:"id"`
	Config SetupConfig `json:"config"`
}

// SetupLog is output of a setup.
type SetupLog struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// SetupStep reports a step's state.
type SetupStep struct {
	ID     string `json:"id"`
	Step   string `json:"step"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// SetupDone ends a setup.
type SetupDone struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// Msg is one WebSocket message (a JSON text frame).
type Msg struct {
	Type string          `json:"type"`
	ID   string          `json:"id,omitempty"` // request ID, for replies
	Data json.RawMessage `json:"data,omitempty"`
}

// NewMsg builds a message with v marshalled as its data (nil = none).
func NewMsg(typ string, v any) (Msg, error) {
	m := Msg{Type: typ}
	if v == nil {
		return m, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return m, err
	}
	m.Data = b
	return m, nil
}

// Decode unmarshals the message's data into v.
func (m Msg) Decode(v any) error {
	if len(m.Data) == 0 {
		return fmt.Errorf("%s: no data", m.Type)
	}
	if err := json.Unmarshal(m.Data, v); err != nil {
		return fmt.Errorf("%s: %w", m.Type, err)
	}
	return nil
}

// Challenge is the server's first message.
type Challenge struct {
	Nonce string `json:"nonce"` // base64url, 32 random bytes
}

// Hello answers a Challenge.
type Hello struct {
	NodeID    int64  `json:"node_id"`
	Signature string `json:"signature"` // base64 ed25519 signature of AuthMessage
	Version   string `json:"version"`   // the agent's build version (source hash)
	Arch      string `json:"arch"`
}

// Welcome tells an approved agent it is connected.
type Welcome struct {
	NodeName string `json:"node_name"`
}

// Update asks the agent to download and install a new binary.
type Update struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"` // hex, of the binary for the agent's arch
}

// Error is a failure reply.
type Error struct {
	Message string `json:"message"`
}

// Facts describe a node; the agent sends them after connecting and every
// few minutes. Every field is display data only, and untrusted: it comes
// from the node.
type Facts struct {
	Hostname    string    `json:"hostname"`
	OSID        string    `json:"os_id"`      // /etc/os-release ID, e.g. "debian"
	OSVersion   string    `json:"os_version"` // VERSION_ID, e.g. "12"
	OSName      string    `json:"os_name"`    // PRETTY_NAME
	Kernel      string    `json:"kernel"`
	Arch        string    `json:"arch"`
	CPUs        int       `json:"cpus"`
	MemTotal    int64     `json:"mem_total"`     // bytes
	MemFree     int64     `json:"mem_available"` // bytes
	DiskTotal   int64     `json:"disk_total"`    // bytes, of /
	DiskFree    int64     `json:"disk_free"`
	Uptime      int64     `json:"uptime"` // seconds
	Version     string    `json:"version"`
	CollectedAt time.Time `json:"collected_at"`
	// Setup state (phase 2); the agent fills them only when it runs as root.
	RebootRequired bool   `json:"reboot_required,omitempty"`
	SSHPorts       []int  `json:"ssh_ports,omitempty"`
	User           bool   `json:"user,omitempty"`          // the coppersmith user exists
	Docker         string `json:"docker,omitempty"`        // rootless Docker server version, "" = not running
	Firewall       string `json:"firewall,omitempty"`      // "active", "inactive" or "" (no ufw)
	AutoUpgrades   bool   `json:"auto_upgrades,omitempty"` // unattended upgrades are on
}

// Limits on what a node reports.
const (
	maxFact    = 256
	maxVersion = 64
)

var versionRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// CleanVersion returns an agent's reported version if it looks like one
// (a source hash, or "dev"), else "".
func CleanVersion(v string) string {
	if !versionRe.MatchString(v) {
		return ""
	}
	return v
}

func clip(s string) string {
	if len(s) <= maxFact {
		return s
	}
	return strings.ToValidUTF8(s[:maxFact], "")
}

// Clip bounds every string a node reported, so an agent cannot store
// unbounded text.
func (f Facts) Clip() Facts {
	f.Hostname, f.OSID, f.OSVersion, f.OSName = clip(f.Hostname), clip(f.OSID), clip(f.OSVersion), clip(f.OSName)
	f.Kernel, f.Arch, f.Version = clip(f.Kernel), clip(f.Arch), CleanVersion(f.Version)
	f.Docker, f.Firewall = clip(f.Docker), clip(f.Firewall)
	if len(f.SSHPorts) > 8 {
		f.SSHPorts = f.SSHPorts[:8]
	}
	return f
}

// EnrollRequest is the agent's one-time enrollment.
type EnrollRequest struct {
	Token     string `json:"token"`
	PublicKey string `json:"public_key"` // base64 ed25519 public key
	Hostname  string `json:"hostname"`
	OSID      string `json:"os_id"`
	OSVersion string `json:"os_version"`
	Arch      string `json:"arch"`
}

// EnrollResponse tells the agent its node ID.
type EnrollResponse struct {
	NodeID   int64  `json:"node_id"`
	NodeName string `json:"node_name"`
}

// Limits on enrollment fields.
const (
	MaxHostname = 253
	MaxOSField  = 64
)

var plainRe = regexp.MustCompile(`^[A-Za-z0-9._-]*$`)

// Validate checks an enrollment request's fields.
func (r EnrollRequest) Validate() error {
	if r.Token == "" {
		return errors.New("missing join token")
	}
	if _, err := ParsePublicKey(r.PublicKey); err != nil {
		return err
	}
	if r.Hostname == "" || len(r.Hostname) > MaxHostname || !plainRe.MatchString(r.Hostname) {
		return errors.New("invalid hostname")
	}
	if len(r.OSID) > MaxOSField || len(r.OSVersion) > MaxOSField || !plainRe.MatchString(r.OSID) || !plainRe.MatchString(r.OSVersion) {
		return errors.New("invalid OS fields")
	}
	if !ValidArch(r.Arch) {
		return fmt.Errorf("unsupported architecture %q (supported: %s)", r.Arch, strings.Join(Arches, ", "))
	}
	return nil
}

// ParsePublicKey decodes a base64 ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(b) != ed25519.PublicKeySize {
		return nil, errors.New("invalid public key")
	}
	return ed25519.PublicKey(b), nil
}

// EncodePublicKey is the base64 form of a public key.
func EncodePublicKey(pub ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(pub)
}

// Fingerprint is the SHA-256 fingerprint of a public key, in the style of
// ssh-keygen: "SHA256:" + unpadded base64.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// AuthMessage is what an agent signs to answer a challenge. It binds the
// signature to the node ID and to this server's challenge.
func AuthMessage(nodeID int64, nonce string) []byte {
	return []byte("coppersmith-auth-v1\n" + strconv.FormatInt(nodeID, 10) + "\n" + nonce)
}

// DownloadMessage is what an agent signs to download a binary.
func DownloadMessage(nodeID int64, arch string, unix int64) []byte {
	return []byte("coppersmith-download-v1\n" + strconv.FormatInt(nodeID, 10) + "\n" + arch + "\n" + strconv.FormatInt(unix, 10))
}

// Sign signs msg and returns the base64 signature.
func Sign(priv ed25519.PrivateKey, msg []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg))
}

// Verify checks a base64 signature of msg.
func Verify(pub ed25519.PublicKey, msg []byte, sig string) bool {
	b, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(b) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, msg, b)
}

// FreshTime reports whether a signed timestamp is within MaxSkew of now.
func FreshTime(unix int64, now time.Time) bool {
	d := now.Sub(time.Unix(unix, 0))
	return d < MaxSkew && d > -MaxSkew
}
