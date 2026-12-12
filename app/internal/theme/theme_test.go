package theme

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

// TestBuiltins: every built-in theme passes the import's checks, its
// secondary text is readable too, and its states stand out.
func TestBuiltins(t *testing.T) {
	for _, b := range Builtins {
		got, err := Parse(bytes.NewReader(b.JSON()))
		if err != nil {
			t.Errorf("%s: %v", b.Name, err)
			continue
		}
		if got != b.Theme {
			t.Errorf("%s changed by an export and import", b.Name)
		}
		c := b.Colors
		for name, p := range map[string][2]string{"muted on surface": {c.Muted, c.Surface}, "muted on background": {c.Muted, c.Background}, "muted on inset": {c.Muted, c.Inset},
			"error on background": {c.Error, c.Background}, "quiet bar text": {mix(c.BarText, c.Bar, .2), c.Bar}} {
			if r := Contrast(p[0], p[1]); r < 4.5 {
				t.Errorf("%s: %s is %.1f", b.Name, name, r)
			}
		}
		for name, v := range map[string]string{"ok": c.OK, "warning": c.Warning, "info": c.Info} {
			if r := Contrast(v, c.Surface); r < 2.5 {
				t.Errorf("%s: %s on surface is %.1f", b.Name, name, r)
			}
		}
	}
}

func TestParseRefuses(t *testing.T) {
	good := string(Builtins[0].JSON())
	for name, c := range map[string][2]string{
		"not JSON":         {good, "body { color: red }"},
		"trailing text":    {good, good + "{}"},
		"unknown field":    {`"scheme"`, `"css": "x", "scheme"`},
		"version":          {`"copperforge_theme": 1`, `"copperforge_theme": 2`},
		"no name":          {`"Ember"`, `"  "`},
		"long name":        {`"Ember"`, `"` + strings.Repeat("x", 41) + `"`},
		"scheme":           {`"dark"`, `"auto"`},
		"injected CSS":     {`"#cccccc"`, `"#cccccc; } body { display: none"`},
		"short hex":        {`"#cccccc"`, `"#ccc"`},
		"unreadable text":  {`"text": "#cccccc"`, `"text": "#333333"`},
		"missing a colour": {`"muted": "#a3a6a4",`, ``},
	} {
		in := strings.Replace(good, c[0], c[1], 1)
		if in == good {
			t.Fatalf("%s: nothing replaced", name)
		}
		if _, err := Parse(strings.NewReader(in)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if _, err := Parse(strings.NewReader(strings.Repeat(" ", MaxFile+1))); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("a large file: %v", err)
	}
	up, err := Parse(strings.NewReader("\xef\xbb\xbf" + strings.Replace(good, "#c26e5b", "#C26E5B", 1)))
	if err != nil || up.Colors.Accent != "#c26e5b" {
		t.Errorf("upper case and BOM: %v %s", err, up.Colors.Accent)
	}
}

// TestCSSReadable: the shades mixed for links, buttons and statuses can be
// read in every built-in theme.
func TestCSSReadable(t *testing.T) {
	for _, b := range Builtins {
		v := map[string]string{}
		for _, m := range regexp.MustCompile(`--damn-([a-z-]+): (#[0-9a-f]{6});`).FindAllStringSubmatch(b.CSS(), -1) {
			v[m[1]] = m[2]
		}
		for _, p := range [][2]string{{"text", "sunken"}, {"text", "accent-soft"}, {"accent-text", "bg"}, {"accent-text", "surface"}, {"on-accent", "accent"}, {"on-accent", "accent-hover"},
			{"on-second", "second"}, {"ok", "ok-soft"}, {"warn", "warn-soft"}, {"danger", "danger-soft"}, {"on-danger", "danger"}, {"info", "info-soft"}, {"bar-muted", "bar"}} {
			if v[p[0]] == "" || v[p[1]] == "" {
				t.Fatalf("%s: --damn-%s or --damn-%s is not set", b.Name, p[0], p[1])
			}
			if r := Contrast(v[p[0]], v[p[1]]); r < 4.5 {
				t.Errorf("%s: %s on %s is %.1f", b.Name, p[0], p[1], r)
			}
		}
	}
}
