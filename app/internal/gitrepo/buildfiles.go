package gitrepo

import (
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing/object"
)

// Limits for BuildFiles (issue #98).
const (
	maxBuildFile  = 8_000  // characters kept per file
	maxBuildFiles = 40_000 // characters in total
	maxBuildCount = 40     // files
	maxBuildDepth = 3      // directories below the root a manifest may sit in
)

// toolchainFiles pin a language or tool version; read at any depth up to
// maxBuildDepth, the root included. Matching is case-insensitive.
var toolchainFiles = []string{".nvmrc", ".node-version", ".tool-versions", ".python-version", ".ruby-version",
	".java-version", ".go-version", "rust-toolchain", "rust-toolchain.toml", "go.work", "bunfig.toml", "pnpm-workspace.yaml"}

// devConfigPrefixes name dev server and bundler configurations
// (vite.config.ts, next.config.mjs, ...).
var devConfigPrefixes = []string{"vite.config.", "next.config.", "nuxt.config.", "svelte.config.", "astro.config.",
	"remix.config.", "angular.json", "webpack.config.", "manage.py"}

// ciRoot are CI configuration files at the root.
var ciRoot = []string{".gitlab-ci.yml", ".woodpecker.yml", ".drone.yml", ".travis.yml", "azure-pipelines.yml", "bitbucket-pipelines.yml"}

// ciDirs hold CI workflow files.
var ciDirs = []string{".github/workflows/", ".gitea/workflows/", ".forgejo/workflows/", ".woodpecker/", ".circleci/"}

// buildFileKind ranks a path as material for sandbox settings: 0 = not
// wanted, lower numbers first. Toolchain pins and manifests come before CI
// files, which can be long, so they cannot be crowded out of the budget.
func buildFileKind(p string) int {
	base := strings.ToLower(path.Base(p))
	dir := path.Dir(p)
	depth := 0
	if dir != "." {
		depth = strings.Count(dir, "/") + 1
	}
	lower := strings.ToLower(p)
	for _, d := range ciDirs {
		if strings.HasPrefix(lower, d) && strings.Count(strings.TrimPrefix(lower, d), "/") <= 1 {
			return 3
		}
	}
	if depth == 0 {
		for _, f := range ciRoot {
			if base == f {
				return 3
			}
		}
	}
	if depth > maxBuildDepth {
		return 0
	}
	for _, f := range toolchainFiles {
		if base == strings.ToLower(f) {
			return 1
		}
	}
	for _, pre := range devConfigPrefixes {
		if strings.HasPrefix(base, pre) {
			return 4
		}
	}
	// Root manifests are already in Manifests.
	if depth > 0 {
		for _, f := range manifestFiles {
			if base == strings.ToLower(f) {
				return 2
			}
		}
	}
	return 0
}

// readBuildFiles fills imp.BuildFiles: toolchain version files first, then
// manifests below the root, CI configurations and dev server
// configurations, shallow paths before deep ones.
func readBuildFiles(tree *object.Tree, imp *Imported) {
	type cand struct {
		path string
		kind int
	}
	var cands []cand
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, e, err := walker.Next()
		if err != nil {
			break
		}
		if !e.Mode.IsFile() || skippedPath(name) {
			continue
		}
		if k := buildFileKind(name); k > 0 {
			cands = append(cands, cand{name, k})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].kind != cands[j].kind {
			return cands[i].kind < cands[j].kind
		}
		di, dj := strings.Count(cands[i].path, "/"), strings.Count(cands[j].path, "/")
		if di != dj {
			return di < dj
		}
		return cands[i].path < cands[j].path
	})
	var b strings.Builder
	n := 0
	for _, c := range cands {
		if n >= maxBuildCount {
			break
		}
		text, ok := readPath(tree, c.path)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		if r := []rune(text); len(r) > maxBuildFile {
			text = string(r[:maxBuildFile]) + "\n[… truncated by Copperforge]"
		}
		section := fmt.Sprintf("## %s\n\n%s\n\n", c.path, strings.TrimSpace(text))
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(section) > maxBuildFiles {
			continue // a smaller file may still fit
		}
		b.WriteString(section)
		n++
	}
	imp.BuildFiles = strings.TrimSpace(b.String())
}

// readPath returns the content of the file at p in tree when it is valid
// UTF-8 text.
func readPath(tree *object.Tree, p string) (string, bool) {
	f, err := tree.File(p)
	if err != nil {
		return "", false
	}
	r, err := f.Reader()
	if err != nil {
		return "", false
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, 4*maxBuildFile+1))
	if err != nil || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", false
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n"), true
}
