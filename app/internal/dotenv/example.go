package dotenv

import (
	"regexp"
	"strings"
)

// MaxOptions bounds the variables read from a project's example files.
const MaxOptions = 200

const maxHelp = 400 // characters kept of a variable's comment

// Option is a variable an example file (.env.example) documents.
type Option struct {
	Name     string
	Example  string // the value in the file
	Help     string // the comment above it or on its line
	Optional bool   // the line is commented out
}

var (
	// A commented-out variable; prose such as "# note = x" is not one.
	offRe = regexp.MustCompile(`^#[ \t]*([A-Z_][A-Z0-9_]*=.*)$`)
	// The inline comment of a line.
	inlineRe = regexp.MustCompile(`[ \t]#[ \t]*(.*)$`)
)

// ParseExample reads an example file (issue #185). Unlike Parse it never
// fails: people write these files for people, so a line it cannot read is
// skipped.
func ParseExample(text string) []Option {
	var out []Option
	index := map[string]int{}
	var comment []string
	for _, line := range strings.Split(Normalize(text), "\n") {
		line = strings.TrimSpace(line)
		off := false
		if m := offRe.FindStringSubmatch(line); m != nil {
			line, off = m[1], true
		}
		if line == "" {
			comment = nil // a heading or a note about nothing in particular
			continue
		}
		if line[0] == '#' {
			if c := strings.TrimSpace(strings.Trim(line, "#=-*~ \t")); c != "" {
				comment = append(comment, c)
			}
			continue
		}
		entries, err := Parse(line)
		if err != nil || len(entries) != 1 || !ValidName(entries[0].Name) {
			comment = nil
			continue
		}
		o := Option{Name: entries[0].Name, Example: entries[0].Value(), Optional: off}
		if m := inlineRe.FindStringSubmatch(line); m != nil && !strings.Contains(entries[0].raw, "#") {
			comment = append(comment, m[1])
		}
		o.Help = clip(strings.Join(comment, " "), maxHelp)
		comment = nil
		if i, ok := index[o.Name]; ok {
			// The line that is not commented out describes the variable.
			if out[i].Optional && !o.Optional {
				if o.Help == "" {
					o.Help = out[i].Help
				}
				out[i] = o
			}
			continue
		}
		if len(out) == MaxOptions {
			break
		}
		index[o.Name] = len(out)
		out = append(out, o)
	}
	return out
}

func clip(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

// harmless values are no secret whatever the variable is called.
var harmless = regexp.MustCompile(`^(true|false|yes|no|on|off|[0-9.]+|https?://[^@?#\s]*)$`)

// A URL with a user name or password, whatever the variable is called.
var loginURL = regexp.MustCompile(`://[^/?#\s]*@`)

// LooksSecret reports whether a suggested value would be a made-up or
// copied secret: one for a variable whose name says it is secret, or a URL
// that holds a login.
func LooksSecret(name, value string) bool {
	return loginURL.MatchString(value) || value != "" && secretName.MatchString(name) && !harmless.MatchString(value)
}
