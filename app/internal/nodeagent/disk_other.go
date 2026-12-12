//go:build !linux

package nodeagent

// diskUsage is only implemented on Linux, the only system nodes run.
func diskUsage(string) (total, free int64) { return 0, 0 }
