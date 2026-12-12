// Package container detects whether the process runs inside a container.
//
// Copperforge is only supported under Docker Compose; refusing to start on a bare
// host avoids accidentally writing the database or API keys outside the volume.
package container

import "os"

// markers are files container runtimes create in every container.
var markers = []string{
	"/.dockerenv",        // Docker
	"/run/.containerenv", // Podman / Buildah
}

// Detected reports whether a container runtime marker file is present.
func Detected() bool {
	for _, m := range markers {
		if _, err := os.Stat(m); err == nil {
			return true
		}
	}
	return false
}
