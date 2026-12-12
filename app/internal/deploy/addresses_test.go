package deploy

import (
	"regexp"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// execEnv mirrors nodeproto's execEnvRe: every entry must pass it.
var execEnv = regexp.MustCompile(`^COPPERFORGE_[A-Z_]{1,40}=[A-Za-z0-9._:/@+,-]{0,256}$`)

func TestAddressEnv(t *testing.T) {
	env, note := AddressEnv([]store.AppURL{
		{URL: "https://pwdev.example.com", Label: "pwdev.example.com", Tunnel: true},
		{URL: "http://[fd00::1]:8081", Label: "[fd00::1]:8081"}, // IPv6: the agent would refuse it
		{URL: "http://10.0.0.21:8081", Label: "10.0.0.21:8081"},
	})
	want := []string{"COPPERFORGE_PUBLIC_URL=https://pwdev.example.com", "COPPERFORGE_HOSTNAMES=pwdev.example.com,10.0.0.21:8081"}
	if strings.Join(env, "|") != strings.Join(want, "|") {
		t.Fatalf("env %q", env)
	}
	if !strings.Contains(note, "pwdev.example.com") {
		t.Errorf("note %q", note)
	}
	if env, _ := AddressEnv(nil); env != nil {
		t.Errorf("no addresses: %q", env)
	}
	// A long list stops before the agent's limit.
	var many []store.AppURL
	for i := 0; i < 40; i++ {
		h := strings.Repeat("a", 20) + string(rune('a'+i%26)) + ".example.com"
		many = append(many, store.AppURL{URL: "https://" + h, Label: h, Tunnel: true})
	}
	env, _ = AddressEnv(many)
	for _, e := range env {
		if !execEnv.MatchString(e) {
			t.Errorf("entry the agent refuses: %q", e)
		}
	}
}
