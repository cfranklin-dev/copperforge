package nodeproto

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// App execs (issue #126 phase 5): Copperforge asks the agent to run a
// script AS THE COPPERSMITH USER, never as root: a deployment's fixed
// deploy script, a release extraction, or a troubleshooting check. The
// script comes from Copperforge's own code (package deploy); arguments and
// environment values are validated plain text. The agent refuses to run
// one when it cannot drop to coppersmith.

// Messages.
const (
	TypeAppExec       = "app_exec"        // S→A request (Msg.ID): AppExec
	TypeAppExecLog    = "app_exec_log"    // A→S: AppExecLog, output while it runs
	TypeAppExecDone   = "app_exec_done"   // A→S reply (same Msg.ID): AppExecDone
	TypeAppExecCancel = "app_exec_cancel" // S→A: AppExecCancel
	TypeFirewall      = "firewall"        // S→A request (Msg.ID): SetupConfig; only the firewall step runs
	TypeFirewallDone  = "firewall_done"   // A→S reply (same Msg.ID): FirewallDone
)

// Limits on app execs.
const (
	MaxAppExecs     = 3                     // at once per node
	MaxScript       = 16 << 10              // bytes of script
	MaxExecArgs     = 16                    // positional parameters
	MaxExecTimeout  = 60 * 60               // seconds
	MaxExecCapture  = 64 << 10              // bytes of output returned in AppExecDone
	MaxExecLogChunk = 64 << 10              // bytes of output per app_exec_log
	MaxReleaseBytes = 512 << 20             // a release archive
	ArchivePath     = "/agent/deployments/" // + id + "/archive"
)

// Release is a deployment's archive the agent downloads (a signed request
// bound to the node and deployment) and extracts, as coppersmith, into a
// fresh directory that then replaces ~/apps/<Dir>.
type Release struct {
	DeploymentID int64  `json:"deployment_id"`
	SHA256       string `json:"sha256"` // hex
	Size         int64  `json:"size"`
}

// AppExec runs Script with `sh -e -s -- Args...` as coppersmith, in
// ~/apps/<Dir> (the home directory when Dir is empty).
type AppExec struct {
	ID      string   `json:"id"`
	Script  string   `json:"script"`
	Args    []string `json:"args,omitempty"`
	Env     []string `json:"env,omitempty"` // COPPERFORGE_*=value
	Dir     string   `json:"dir,omitempty"`
	Release *Release `json:"release,omitempty"` // extracted before the script runs
	Timeout int      `json:"timeout"`           // seconds
	Capture bool     `json:"capture,omitempty"` // return the output's tail in AppExecDone
}

// AppExecLog is output of a running exec.
type AppExecLog struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// AppExecDone ends an exec. Exit is -1 when it did not run to an exit.
type AppExecDone struct {
	ID     string `json:"id"`
	Exit   int    `json:"exit"`
	Error  string `json:"error,omitempty"`
	Output string `json:"output,omitempty"` // tail, when Capture
}

// AppExecCancel stops an exec (its process group is killed).
type AppExecCancel struct {
	ID string `json:"id"`
}

// FirewallDone answers a firewall request.
type FirewallDone struct {
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
}

var (
	appDirRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	execArgRe = regexp.MustCompile(`^[A-Za-z0-9._:/@+=,-]{0,512}$`)
	execEnvRe = regexp.MustCompile(`^COPPERFORGE_[A-Z_]{1,40}=[A-Za-z0-9._:/@+,-]{0,256}$`)
	hexRe     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidAppDir reports whether d can name an app directory under ~/apps.
func ValidAppDir(d string) bool { return appDirRe.MatchString(d) && !strings.Contains(d, "..") }

// Validate checks an exec request; the agent runs only valid ones.
func (e AppExec) Validate() error {
	switch {
	case !ValidShellID(e.ID):
		return errors.New("invalid exec ID")
	case e.Script == "" || len(e.Script) > MaxScript:
		return errors.New("invalid script")
	case len(e.Args) > MaxExecArgs:
		return errors.New("too many arguments")
	case e.Timeout < 1 || e.Timeout > MaxExecTimeout:
		return errors.New("invalid timeout")
	case e.Dir != "" && !ValidAppDir(e.Dir):
		return fmt.Errorf("invalid app directory %q", e.Dir)
	case e.Release != nil && (e.Dir == "" || e.Release.DeploymentID <= 0 || !hexRe.MatchString(e.Release.SHA256) ||
		e.Release.Size <= 0 || e.Release.Size > MaxReleaseBytes):
		return errors.New("invalid release")
	}
	for _, a := range e.Args {
		if !execArgRe.MatchString(a) {
			return fmt.Errorf("invalid argument %q", a)
		}
	}
	for _, v := range e.Env {
		if !execEnvRe.MatchString(v) {
			// Name only: a value may be a secret (a tunnel token).
			name, _, _ := strings.Cut(v, "=")
			if len(name) > 60 {
				name = name[:60]
			}
			return fmt.Errorf("invalid environment entry %q", name)
		}
	}
	return nil
}

// ArchiveMessage is what an agent signs to download a release archive.
func ArchiveMessage(nodeID, deploymentID, unix int64) []byte {
	return []byte(fmt.Sprintf("coppersmith-archive-v1\n%d\n%d\n%d", nodeID, deploymentID, unix))
}
