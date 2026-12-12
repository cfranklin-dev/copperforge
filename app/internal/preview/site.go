package preview

import (
	"path"
	"regexp"
	"sort"
	"strings"
)

// A design site (issue #68) is a prototype of several files: pages, a
// stylesheet, a script. A design step writes each file as a fenced code
// block whose info string names it, for example
//
//	```html file=index.html
//	```css file=styles.css
//
// and Copperforge serves the files as a small static website at a
// sandboxed, linkable address, so pages can link to each other and share
// assets with relative URLs.

// MaxSiteFiles bounds the files of one design site.
const MaxSiteFiles = 40

// Index is the page a design site opens on.
const Index = "index.html"

// namedFence matches a fenced code block whose info string has
// file=<path> (or path= / title=), capturing the path and the content.
var namedFence = regexp.MustCompile("(?ms)^[ \t]*(?:```|~~~)[ \t]*[A-Za-z0-9+_-]*[ \t]+(?:file|path|title)=\"?([^\"\\s]+)\"?[^\n]*\n(.*?)\n[ \t]*(?:```|~~~)[ \t]*$")

var segment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// contentTypes are the file types a design site may hold; anything else is
// ignored. All of them are text, since they come from model output. Module
// scripts are left out: they load in CORS mode, which an opaque-origin page
// cannot pass.
var contentTypes = map[string]string{
	".html": "text/html; charset=utf-8",
	".htm":  "text/html; charset=utf-8",
	".css":  "text/css; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".svg":  "image/svg+xml",
	".json": "application/json",
	".txt":  "text/plain; charset=utf-8",
}

// ContentType returns the content type of a site file path, or "" when the
// type is not allowed.
func ContentType(p string) string { return contentTypes[strings.ToLower(path.Ext(p))] }

// CleanPath returns p as a safe relative site path, or "" when it is not
// one: no absolute paths, no "..", no hidden or odd segments, and an
// allowed file type.
func CleanPath(p string) string {
	p = strings.TrimPrefix(strings.TrimSpace(p), "./")
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || len(p) > 200 {
		return ""
	}
	parts := strings.Split(p, "/")
	if len(parts) > 4 {
		return ""
	}
	for _, s := range parts {
		if !segment.MatchString(s) || strings.Contains(s, "..") {
			return ""
		}
	}
	if ContentType(p) == "" {
		return ""
	}
	return p
}

// Site is a multi-file prototype: path to content.
type Site map[string]string

// Paths returns the site's file paths, the index first, then sorted.
func (s Site) Paths() []string {
	var out []string
	for p := range s {
		if p != Index {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	if _, ok := s[Index]; ok {
		out = append([]string{Index}, out...)
	}
	return out
}

// ExtractSite returns the design site in output: every named fenced block
// with a safe path (the first block wins for a repeated path). Without an
// index.html, a lone HTML page becomes the index; a single-document
// prototype (Extract) becomes a site of one page. It reports false when
// output holds no prototype, or the files exceed MaxSiteFiles or MaxSize.
func ExtractSite(output string) (Site, bool) {
	site := Site{}
	size := 0
	for _, m := range namedFence.FindAllStringSubmatch(output, -1) {
		p := CleanPath(m[1])
		if p == "" {
			continue
		}
		if _, dup := site[p]; dup {
			continue
		}
		site[p] = m[2]
		size += len(m[2])
	}
	if len(site) > MaxSiteFiles || size > MaxSize {
		return nil, false
	}
	if _, ok := site[Index]; !ok {
		var pages []string
		for p := range site {
			if strings.HasSuffix(p, ".html") {
				pages = append(pages, p)
			}
		}
		switch {
		case len(pages) == 1:
			site[Index] = site[pages[0]]
		case len(pages) == 0:
			doc, ok := Extract(output)
			if !ok {
				return nil, false
			}
			site[Index] = doc
		default:
			return nil, false
		}
	}
	return site, true
}
