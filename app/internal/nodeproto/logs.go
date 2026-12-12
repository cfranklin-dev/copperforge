package nodeproto

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Monitored logs (issue #126 phase 4). The agent tails each source as the
// unprivileged coppersmith user (in the adm and systemd-journal groups),
// never as root, keeps the last LogBuffer lines of each, and streams new
// lines while someone watches the node's Logs tab.

// Log source kinds.
const (
	LogFile    = "file"    // a file, followed across rotation (tail -F)
	LogJournal = "journal" // a systemd unit's journal (journalctl -u)
	LogDocker  = "docker"  // a rootless container's output (docker logs)
)

// Limits on logs.
const (
	MaxLogSources = 20
	LogBuffer     = 1000 // lines kept per source
	MaxLogLine    = 2000 // bytes kept of one line
)

// Messages.
const (
	TypeLogsConfig     = "logs_config"      // S→A: LogsConfig, the sources to tail
	TypeLogsWatch      = "logs_watch"       // S→A: LogsWatch, stream new lines or stop
	TypeLogLines       = "log_lines"        // A→S: LogLines
	TypeLogsSnapshot   = "logs_snapshot"    // S→A request (Msg.ID): the buffered lines
	TypeLogsSnapshotOK = "logs_snapshot_ok" // A→S reply (same Msg.ID): LogsSnapshot
	TypeInventory      = "inventory"        // S→A request (Msg.ID): what could be monitored
	TypeInventoryOK    = "inventory_ok"     // A→S reply (same Msg.ID): Inventory
)

// LogSource is one monitored log.
type LogSource struct {
	Kind   string `json:"kind"`
	Target string `json:"target"` // the path, unit or container name
}

// String is the source in ParseLogSource's syntax ("journal:nginx.service";
// files are their path).
func (l LogSource) String() string {
	if l.Kind == LogFile {
		return l.Target
	}
	return l.Kind + ":" + l.Target
}

var (
	logPathRe   = regexp.MustCompile(`^/[A-Za-z0-9._/@+-]{1,255}$`)
	logUnitRe   = regexp.MustCompile(`^[A-Za-z0-9@._:\\-]{1,128}$`)
	logDockerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// ParseLogSource reads one source: an absolute file path (or
// "file:/path"), "journal:<unit>" or "docker:<container>". Only plain
// characters are allowed; the agent passes them as arguments, never
// through a shell.
func ParseLogSource(s string) (LogSource, error) {
	s = strings.TrimSpace(s)
	kind, target, ok := strings.Cut(s, ":")
	if !ok || strings.HasPrefix(s, "/") {
		kind, target = LogFile, s
	}
	switch kind {
	case LogFile:
		if !logPathRe.MatchString(target) || path.Clean(target) != target || strings.Contains(target, "/../") {
			return LogSource{}, fmt.Errorf("%q is not an absolute file path", s)
		}
	case LogJournal:
		if !logUnitRe.MatchString(target) {
			return LogSource{}, fmt.Errorf("%q is not a systemd unit", s)
		}
	case LogDocker:
		if !logDockerRe.MatchString(target) {
			return LogSource{}, fmt.Errorf("%q is not a container name", s)
		}
	default:
		return LogSource{}, fmt.Errorf("%q: use a file path, journal:<unit> or docker:<container>", s)
	}
	return LogSource{Kind: kind, Target: target}, nil
}

// ParseLogSources reads one source per line (blank lines skipped,
// duplicates dropped).
func ParseLogSources(text string) ([]LogSource, error) {
	var out []LogSource
	seen := map[LogSource]bool{}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		l, err := ParseLogSource(line)
		if err != nil {
			return nil, err
		}
		if !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	if len(out) > MaxLogSources {
		return nil, fmt.Errorf("at most %d log sources", MaxLogSources)
	}
	return out, nil
}

// FormatLogSources writes sources one per line.
func FormatLogSources(ls []LogSource) string {
	parts := make([]string, len(ls))
	for i, l := range ls {
		parts[i] = l.String()
	}
	return strings.Join(parts, "\n")
}

// ValidLogSources checks sources from the other side.
func ValidLogSources(ls []LogSource) error {
	if len(ls) > MaxLogSources {
		return errors.New("too many log sources")
	}
	for _, l := range ls {
		if got, err := ParseLogSource(l.String()); err != nil || got != l {
			return fmt.Errorf("invalid log source %q", l.String())
		}
	}
	return nil
}

// LogsConfig lists the sources to tail.
type LogsConfig struct {
	Sources []LogSource `json:"sources"`
}

// LogsWatch turns streaming of new lines on or off.
type LogsWatch struct {
	On bool `json:"on"`
}

// LogLines are new lines of a source (its String()).
type LogLines struct {
	Source string   `json:"source"`
	Lines  []string `json:"lines"`
}

// LogsSnapshot is every source's buffered lines and state.
type LogsSnapshot struct {
	Lines  map[string][]string `json:"lines"`
	Status map[string]string   `json:"status"` // "" = tailing, else why not
}

// Inventory is what the node could monitor, for "Recommend with Claude".
// It is untrusted data from the node.
type Inventory struct {
	Services   []string `json:"services"`   // running systemd services
	Containers []string `json:"containers"` // coppersmith's containers: "name image"
	Listening  []string `json:"listening"`  // "address process"
	LogFiles   []string `json:"log_files"`  // under /var/log and ~coppersmith/apps
}

// Clip bounds an inventory's lists and strings.
func (inv Inventory) Clip() Inventory {
	f := func(in []string, n int) []string {
		var out []string
		for _, s := range in {
			if len(out) == n {
				break
			}
			out = append(out, clip(s))
		}
		return out
	}
	return Inventory{Services: f(inv.Services, 200), Containers: f(inv.Containers, 100), Listening: f(inv.Listening, 100), LogFiles: f(inv.LogFiles, 300)}
}
