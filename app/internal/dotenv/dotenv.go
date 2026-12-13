// Package dotenv reads and edits .env files as docker compose's env_file
// understands them (issue #183): NAME=value lines, optionally quoted,
// comments and blank lines. Edits keep every other line as it is. Errors
// name lines, never their contents, which may be secrets.
package dotenv

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// MaxSize bounds a file in bytes; a file of this size still fits, base64
// encoded, in the output a node returns (nodeproto.MaxExecCapture).
const MaxSize = 32 << 10

// Entry is one variable of a file.
type Entry struct {
	Name  string
	raw   string // the value as written, with its quotes
	start int    // byte offsets of its lines in the file
	end   int
}

var (
	nameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	lineRe = regexp.MustCompile(`^[ \t]*(?:export[ \t]+)?([A-Za-z_][A-Za-z0-9_.-]*)[ \t]*([=:]?)[ \t]*`)
	bareRe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+,=-]+$`)
	// A name that says its value is secret.
	secretName = regexp.MustCompile(`(?i)(SECRET|TOKEN|KEY|PASS|PWD|CREDENTIAL|PRIVATE|AUTH|DSN|SALT)`)
	plainWord  = regexp.MustCompile(`^([a-z]+|[0-9.:]+|https?://[^@?#]*)$`)
)

// ValidName reports whether a new variable may have this name.
func ValidName(name string) bool { return nameRe.MatchString(name) }

// Normalize turns CRLF line ends (browsers send them) into LF.
func Normalize(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// Parse returns a file's variables in order.
func Parse(text string) ([]Entry, error) {
	if len(text) > MaxSize {
		return nil, fmt.Errorf("the file is larger than %d KiB", MaxSize>>10)
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, errors.New("the file is not plain text")
	}
	var out []Entry
	line := 1
	for pos := 0; pos < len(text); {
		end := lineEnd(text, pos)
		trimmed := strings.TrimSpace(text[pos:end])
		if trimmed == "" || trimmed[0] == '#' {
			pos, line = end, line+1
			continue
		}
		m := lineRe.FindStringSubmatchIndex(text[pos:end])
		if m == nil {
			return nil, fmt.Errorf("line %d is not NAME=value", line)
		}
		e := Entry{Name: text[pos+m[2] : pos+m[3]], start: pos}
		value := pos + m[1]
		rest := strings.TrimSpace(text[value:end])
		switch {
		case m[4] == m[5]: // a bare name
			if rest != "" && rest[0] != '#' {
				return nil, fmt.Errorf("line %d is not NAME=value", line)
			}
		case rest != "" && (rest[0] == '\'' || rest[0] == '"'):
			stop := closing(text, value)
			if stop < 0 {
				return nil, fmt.Errorf("line %d opens a quote that never closes", line)
			}
			e.raw = text[value : stop+1]
			end = lineEnd(text, stop)
		default:
			if i := strings.Index(rest, " #"); i >= 0 {
				rest = strings.TrimSpace(rest[:i])
			}
			e.raw = rest
		}
		e.end = end
		out = append(out, e)
		line += strings.Count(text[pos:end], "\n")
		pos = end
	}
	return out, nil
}

// lineEnd is the offset after the line that holds pos.
func lineEnd(text string, pos int) int {
	if i := strings.IndexByte(text[pos:], '\n'); i >= 0 {
		return pos + i + 1
	}
	return len(text)
}

// closing finds the quote that closes the one at pos (-1 = none); a
// backslash escapes the next character.
func closing(text string, pos int) int {
	for i := pos + 1; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case text[pos]:
			return i
		}
	}
	return -1
}

// Names are the variables' names in order, each once.
func Names(entries []Entry) []string {
	var out []string
	seen := map[string]bool{}
	for _, e := range entries {
		if !seen[e.Name] {
			seen[e.Name] = true
			out = append(out, e.Name)
		}
	}
	return out
}

// Empty reports whether the variable has no value.
func (e Entry) Empty() bool { return e.Value() == "" }

// Value is the variable's value without quotes and escapes.
func (e Entry) Value() string {
	if len(e.raw) < 2 || (e.raw[0] != '"' && e.raw[0] != '\'') {
		return e.raw
	}
	body := e.raw[1 : len(e.raw)-1]
	if e.raw[0] == '\'' {
		return body
	}
	var b strings.Builder
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' || i+1 == len(body) {
			b.WriteByte(body[i])
			continue
		}
		i++
		switch body[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case '\\', '"', '$':
			b.WriteByte(body[i])
		default:
			b.WriteByte('\\')
			b.WriteByte(body[i])
		}
	}
	return b.String()
}

// Quote writes a value so that compose reads exactly it back: bare when
// that is safe, else in single quotes (literal), else in double quotes
// with escapes. The result is always one line: the node filters the
// managed database's names out of the file by line.
func Quote(v string) string {
	switch {
	case v == "" || bareRe.MatchString(v):
		return v
	case !strings.ContainsAny(v, "'\\\n\r\t"):
		return "'" + v + "'"
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(v) + `"`
}

// Set replaces a variable's value, or adds the variable at the end.
func Set(text, name, value string) (string, error) {
	if !ValidName(name) {
		return "", errors.New("a name has letters, digits and _, and does not start with a digit")
	}
	entries, err := Parse(text)
	if err != nil {
		return "", err
	}
	last := -1
	for i, e := range entries {
		if e.Name == name {
			last = i
		}
	}
	line := name + "=" + Quote(value) + "\n"
	if last < 0 {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += line
	} else {
		text = rewrite(text, entries, name, last, line)
	}
	_, err = Parse(text) // the size
	return text, err
}

// Delete removes a variable; false when the file does not have it.
func Delete(text, name string) (string, bool, error) {
	entries, err := Parse(text)
	if err != nil {
		return "", false, err
	}
	out := rewrite(text, entries, name, -1, "")
	return out, out != text, nil
}

// rewrite drops the lines of every entry called name, putting line in
// place of the entry with index keep.
func rewrite(text string, entries []Entry, name string, keep int, line string) string {
	var b strings.Builder
	pos := 0
	for i, e := range entries {
		if e.Name != name {
			continue
		}
		b.WriteString(text[pos:e.start])
		if i == keep {
			b.WriteString(line)
		}
		pos = e.end
	}
	b.WriteString(text[pos:])
	return b.String()
}

// Secrets are the values of a file worth hiding in logs: those of names
// that say so, and any other value that is not a plain word, number or
// address (hiding "production" would garble every log).
func Secrets(text string) []string {
	entries, err := Parse(text)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		v := e.Value()
		if len(v) >= 6 && (secretName.MatchString(e.Name) || (len(v) >= 8 && !plainWord.MatchString(v))) {
			out = append(out, v)
		}
	}
	return out
}
