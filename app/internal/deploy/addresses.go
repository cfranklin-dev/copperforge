package deploy

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

// maxEnvValue is the longest value the node agent accepts in an exec
// environment entry (nodeproto's execEnvRe), and envValue its characters.
const maxEnvValue = 256

var envValue = regexp.MustCompile(`^[A-Za-z0-9._:/@+,-]*$`)

// AddressEnv turns an environment's addresses into the exec environment
// entries the compiled compose files interpolate (issue #169):
// COPPERFORGE_PUBLIC_URL (the first address, a tunnel hostname when there
// is one) and COPPERFORGE_HOSTNAMES (every address's host, comma-separated).
// Addresses the agent would refuse (an IPv6 literal, an over-long list)
// are left out, never sent, so one odd address cannot fail a deployment.
// note says what the containers get, for the deployment log.
func AddressEnv(urls []store.AppURL) (env []string, note string) {
	var public string
	var hosts []string
	size := 0
	for _, u := range urls {
		pu, err := url.Parse(u.URL)
		if err != nil || pu.Host == "" || !envValue.MatchString(u.URL) || !envValue.MatchString(pu.Host) {
			continue
		}
		if public == "" && len(u.URL) <= maxEnvValue {
			public = u.URL
		}
		add := len(pu.Host)
		if len(hosts) > 0 {
			add++
		}
		if size+add > maxEnvValue {
			continue
		}
		hosts = append(hosts, pu.Host)
		size += add
	}
	if public == "" {
		return nil, "Addresses: none known yet (" + compose.PublicURLVar + " and " + compose.HostnamesVar + " are empty in the containers)"
	}
	env = []string{compose.PublicURLVar + "=" + public, compose.HostnamesVar + "=" + strings.Join(hosts, ",")}
	return env, fmt.Sprintf("Addresses: %s=%s, %s=%s", compose.PublicURLVar, public, compose.HostnamesVar, strings.Join(hosts, ","))
}
