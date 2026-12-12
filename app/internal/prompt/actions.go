package prompt

import "strings"

// ActionPrefix starts the one-sentence summary the base prompt asks a model
// to write before each action (issue #62). Copperforge stores the summaries
// of a running step, so the project page can show what each agent is doing.
const ActionPrefix = "[action]"

// MaxActionLen bounds one stored action summary, in runes.
const MaxActionLen = 300

// ParseAction returns the summary in line when it is an action line: the
// prefix at the start of the line (after optional spaces or a quote marker),
// followed by text. Over-long summaries are cut to MaxActionLen runes.
func ParseAction(line string) (string, bool) {
	l := strings.TrimLeft(line, " \t>")
	if !strings.HasPrefix(l, ActionPrefix) {
		return "", false
	}
	s := strings.TrimSpace(l[len(ActionPrefix):])
	if s == "" {
		return "", false
	}
	return Truncate(s, MaxActionLen), true
}

// Truncate cuts s to at most n runes, ending in an ellipsis when cut.
func Truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// StripActions removes action lines from text, so the summaries do not
// reach later steps or chat transcripts.
func StripActions(text string) string {
	if !strings.Contains(text, ActionPrefix) {
		return text
	}
	lines := strings.Split(text, "\n")
	out := lines[:0]
	for _, l := range lines {
		if _, ok := ParseAction(l); ok {
			continue
		}
		out = append(out, l)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// ActionScanner finds action lines in streamed text. Feed it deltas in
// order; it calls On with each complete action line's summary.
type ActionScanner struct {
	On   func(summary string)
	line strings.Builder
}

// Write consumes a delta.
func (a *ActionScanner) Write(delta string) {
	for {
		i := strings.IndexByte(delta, '\n')
		if i < 0 {
			if a.line.Len() < 4*MaxActionLen {
				a.line.WriteString(delta)
			}
			return
		}
		a.line.WriteString(delta[:i])
		a.flush()
		delta = delta[i+1:]
	}
}

// Flush handles a final line without a trailing newline.
func (a *ActionScanner) Flush() { a.flush() }

func (a *ActionScanner) flush() {
	if s, ok := ParseAction(a.line.String()); ok && a.On != nil {
		a.On(s)
	}
	a.line.Reset()
}
