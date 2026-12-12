package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/store"
)

//go:embed templates static
var embedded embed.FS

// Flash is a one-time message shown at the top of the next page.
type Flash struct {
	Kind    string // ok | error | warn
	Message string
}

// Page is the data passed to every full-page template.
type Page struct {
	Title     string
	Nav       string
	CSRF      string
	ShowNav   bool
	CanLogout bool
	Portal    bool   // a portal user's session: show the portal nav, never admin links
	UserName  string // portal user's display name
	Flash     *Flash
	Data      any
	// Balance is the API balance estimate for the admin navbar (issue
	// #67); nil for portal users and when it could not be computed.
	Balance *balanceView
	Theme   *pageTheme // the person's colour theme (issue #175); nil = Copperforge's own
}

// levelLink is one entry of an event log's level filter.
type levelLink struct{ Key, Label string }

// eventLevels are the level filters of the activity and project logs.
var eventLevels = []levelLink{{"", "All"}, {"info", "Info"}, {"warn", "Warnings"}, {"error", "Errors"}}

type renderer struct {
	pages  map[string]*template.Template
	assets map[string]string // logical path -> path with content-hash query
}

func newRenderer() (*renderer, error) {
	r := &renderer{pages: map[string]*template.Template{}, assets: map[string]string{}}

	// Fingerprint static assets so browsers can cache them indefinitely.
	err := fs.WalkDir(embedded, "static", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := embedded.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel := strings.TrimPrefix(p, "static/")
		r.assets[rel] = "/static/" + rel + "?v=" + hex.EncodeToString(sum[:])[:12]
		return nil
	})
	if err != nil {
		return nil, err
	}

	pages, err := fs.Glob(embedded, "templates/pages/*.html")
	if err != nil {
		return nil, err
	}
	for _, p := range pages {
		name := strings.TrimSuffix(path.Base(p), ".html")
		files := []string{"templates/layout.html", "templates/partials/*.html", p}
		// A page split into parts (the project page's tabs, issue #110)
		// keeps them in templates/pages/<name>/, parsed for that page only.
		if parts, _ := fs.Glob(embedded, "templates/pages/"+name+"/*.html"); len(parts) > 0 {
			files = append(files, "templates/pages/"+name+"/*.html")
		}
		t, err := template.New(name).Funcs(r.funcs()).ParseFS(embedded, files...)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", p, err)
		}
		r.pages[name] = t
	}
	return r, nil
}

func (r *renderer) funcs() template.FuncMap {
	return template.FuncMap{
		"asset": func(p string) (string, error) {
			if a, ok := r.assets[p]; ok {
				return a, nil
			}
			return "", fmt.Errorf("unknown asset %q", p)
		},
		"fmtTime": func(t any) string {
			if tt := toTime(t); !tt.IsZero() {
				return tt.UTC().Format("2006-01-02 15:04:05 UTC")
			}
			return ""
		},
		"isoTime": func(t any) string {
			if tt := toTime(t); !tt.IsZero() {
				return tt.UTC().Format(time.RFC3339)
			}
			return ""
		},
		"ago":         func(t any) string { return humanizeAgo(toTime(t), time.Now()) },
		"maxQueued":   func() int { return store.MaxQueuedPerWorkflow },
		"levels":      func() []levelLink { return eventLevels },
		"until":       func(t any) string { return humanizeUntil(toTime(t), time.Now()) },
		"duration":    humanizeDuration,
		"statusLabel": func(s string) string { return strings.ReplaceAll(s, "_", " ") },
		"num":         formatInt,
		"money":       money,
		"costMoney":   costMoney,
		"costTokens":  costTokens,
		"truncate": func(n int, s string) string {
			s = strings.TrimSpace(s)
			r := []rune(s)
			if len(r) <= n {
				return s
			}
			return string(r[:n]) + "…"
		},
		"firstLine": func(s string) string {
			s = strings.TrimSpace(s)
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				return s[:i]
			}
			return s
		},
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
		// list makes a list of strings for range (issue #143's selects).
		"list": func(v ...string) []string { return v },
		"dict": func(kv ...any) (map[string]any, error) {
			if len(kv)%2 != 0 {
				return nil, fmt.Errorf("dict: odd number of arguments")
			}
			m := make(map[string]any, len(kv)/2)
			for i := 0; i < len(kv); i += 2 {
				k, ok := kv[i].(string)
				if !ok {
					return nil, fmt.Errorf("dict: key %v is not a string", kv[i])
				}
				m[k] = kv[i+1]
			}
			return m, nil
		},
		"add":      func(a, b int) int { return a + b },
		"size":     humanSize,    // bytes as "1.5 GiB" (node facts, issue #126)
		"seconds":  humanSeconds, // a duration in seconds as "3 d 4 h"
		"len64":    func(b []byte) int64 { return int64(len(b)) },
		"appDir":   store.AppDirName, // a project's app directory on a node (issue #126)
		"short":    shortSHA,
		"contains": strings.Contains,
		"add64":    func(a, b int64) int64 { return a + b },
		// inList reports whether a comma-separated list of IDs holds id.
		"inList": func(list string, id int64) bool {
			for _, f := range strings.Split(list, ",") {
				if strings.TrimSpace(f) == strconv.FormatInt(id, 10) {
					return true
				}
			}
			return false
		},
		"ticketStatuses": func() []string { return store.TicketStatuses },
		"lower":          strings.ToLower,
	}
}

// execute renders the named template from page set into a buffer first, so a
// template error never produces a half-written response.
func (r *renderer) execute(w http.ResponseWriter, status int, page, name string, data any) error {
	t, ok := r.pages[page]
	if !ok {
		return fmt.Errorf("unknown page template %q", page)
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, name, data); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, err := buf.WriteTo(w)
	return err
}

func toTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case *time.Time:
		if t != nil {
			return *t
		}
	}
	return time.Time{}
}

func humanizeAgo(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := now.Sub(t)
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 30*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	default:
		return t.UTC().Format("2006-01-02")
	}
}

// humanizeUntil describes a future time relative to now ("in 3h").
func humanizeUntil(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := t.Sub(now)
	switch {
	case d < time.Minute:
		return "within a minute"
	case d < time.Hour:
		return fmt.Sprintf("in %dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("in %dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("in %dd", int(d.Hours()/24))
	}
}

func humanizeDuration(start, end any) string {
	s, e := toTime(start), toTime(end)
	if s.IsZero() {
		return ""
	}
	if e.IsZero() {
		e = time.Now()
	}
	d := e.Sub(s).Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func formatInt(v any) string {
	var n int64
	switch x := v.(type) {
	case int:
		n = int64(x)
	case int64:
		n = x
	default:
		return fmt.Sprint(v)
	}
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}
