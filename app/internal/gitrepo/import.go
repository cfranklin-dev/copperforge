package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// Imported describes what Import learned about an existing repository.
type Imported struct {
	DefaultBranch string // branch run branches start from
	Commit        string // tip of that branch ("" for an empty remote)
	Empty         bool   // the remote has no branches yet
	Files         []string
	Description   string // first paragraph of the README
	Context       string // documentation files, for the project context

	// Extra material for a Claude analysis (issue #18).
	Tree      []string // file paths of the branch, sorted, capped at maxTreeEntries
	TreeTotal int      // number of files in the branch (len(Tree) may be smaller)
	Manifests string   // build and dependency files at the root, as "## name" sections

	// BuildFiles is extra material for sandbox autofill (issue #98), read only
	// by ReadSandboxMaterial: manifests below the root, toolchain version
	// files and CI configurations, as "## path" sections.
	BuildFiles string
}

// Limits for text read during an import.
const (
	maxImportFile    = 30_000 // characters kept per documentation file
	maxImportContext = 58_000 // stays under the project context limit (60,000, issue #54)
	maxDescription   = 300
	maxTreeEntries   = 3000   // file paths listed for an analysis
	maxManifestFile  = 20_000 // characters kept per manifest file
	maxManifests     = 60_000 // characters of manifest files in total
)

// manifestFiles are root files that describe how a project is built; they are
// read for an analysis. Matching is case-insensitive.
var manifestFiles = []string{"go.mod", "package.json", "pyproject.toml", "requirements.txt", "setup.py", "Cargo.toml",
	"Gemfile", "composer.json", "pom.xml", "build.gradle", "build.gradle.kts", "mix.exs", "deno.json", "tsconfig.json",
	"Makefile", "justfile", "Taskfile.yml", "Dockerfile", "docker-compose.yml", "docker-compose.yaml", "compose.yaml", "compose.yml"}

// importDocs are the documentation files read into the project context, in
// order. Matching is case-insensitive; only the first README variant is used.
var importDocs = []string{"AGENTS.md", "CLAUDE.md", "README.md", "README", "README.rst", "README.txt", "CONTRIBUTING.md"}

// Import connects to an existing repository, picks the branch run branches
// should start from, fetches it and reads its documentation. With keepBranch,
// the project's current default branch is kept when the remote has it;
// otherwise the remote's HEAD wins. It never writes to the remote.
func (m *Manager) Import(ctx context.Context, p Project, keepBranch bool) (Imported, string, error) {
	if p.Remote.URL == "" {
		return Imported{}, "", errors.New("the project has no repository URL")
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return Imported{}, "", err
	}
	a := newAuthState(p.Remote)

	branches, head, err := listRemote(ctx, repo, p.Remote.URL, a)
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return Imported{DefaultBranch: p.DefaultBranch, Empty: true}, a.learned, nil
	}
	if err != nil {
		return Imported{}, a.learned, err
	}
	if len(branches) == 0 {
		return Imported{DefaultBranch: p.DefaultBranch, Empty: true}, a.learned, nil
	}
	p.DefaultBranch = chooseBranch(branches, head, p.DefaultBranch, keepBranch)
	imp := Imported{DefaultBranch: p.DefaultBranch}

	if w, reached := fetch(ctx, repo, p, a); w != "" && !reached {
		return imp, a.learned, errors.New(w)
	}
	_ = setHead(repo, p.DefaultBranch)
	ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true)
	if err != nil {
		return imp, a.learned, fmt.Errorf("read %s: %w", p.DefaultBranch, err)
	}
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return imp, a.learned, fmt.Errorf("read commit: %w", err)
	}
	imp.Commit = commit.Hash.String()
	tree, err := commit.Tree()
	if err != nil {
		return imp, a.learned, fmt.Errorf("read tree: %w", err)
	}
	readDocs(tree, &imp, p.Remote.URL)
	readManifests(tree, &imp)
	listTree(tree, &imp)
	return imp, a.learned, nil
}

// listRemote returns the remote's branch names and the branch its HEAD
// points at ("" when the server does not say).
func listRemote(ctx context.Context, repo *git.Repository, url string, a *authState) (map[string]bool, string, error) {
	auth, err := a.method()
	if err != nil {
		return nil, "", err
	}
	remote, err := repo.Remote(remoteName)
	if err != nil {
		return nil, "", err
	}
	opts := &git.ListOptions{Auth: auth}
	if IsSSH(url) {
		var release func()
		opts.ProxyOptions, release = sshDialOptions(ctx)
		defer release()
	}
	refs, err := remote.ListContext(ctx, opts)
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		return nil, "", err
	}
	if err != nil {
		return nil, "", fmt.Errorf("connect to the remote: %s", a.scrub(strings.TrimSpace(err.Error())))
	}
	branches := map[string]bool{}
	hashes := map[plumbing.Hash][]string{}
	var headRef *plumbing.Reference
	for _, r := range refs {
		switch {
		case r.Name() == plumbing.HEAD:
			headRef = r
		case r.Name().IsBranch():
			b := r.Name().Short()
			branches[b] = true
			hashes[r.Hash()] = append(hashes[r.Hash()], b)
		}
	}
	head := ""
	if headRef != nil {
		if headRef.Type() == plumbing.SymbolicReference && headRef.Target().IsBranch() {
			head = headRef.Target().Short()
		} else if same := hashes[headRef.Hash()]; len(same) > 0 {
			// No symref advertised: pick the branch at HEAD's commit,
			// preferring the conventional names.
			sort.Strings(same)
			head = same[0]
			for _, b := range same {
				if b == "main" || b == "master" {
					head = b
					break
				}
			}
		}
	}
	return branches, head, nil
}

func chooseBranch(branches map[string]bool, head, current string, keep bool) string {
	if keep && branches[current] {
		return current
	}
	for _, b := range []string{head, current, "main", "master", "trunk", "develop"} {
		if b != "" && branches[b] {
			return b
		}
	}
	names := make([]string, 0, len(branches))
	for b := range branches {
		names = append(names, b)
	}
	sort.Strings(names)
	return names[0]
}

// readDocs reads the documentation files at the root of tree into imp.
func readDocs(tree *object.Tree, imp *Imported, url string) {
	byName := map[string]object.TreeEntry{}
	for _, e := range tree.Entries {
		if e.Mode.IsFile() {
			byName[strings.ToLower(e.Name)] = e
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Imported from %s (branch %s at %s).\n", url, imp.DefaultBranch, shortHash(imp.Commit))
	readme := false
	for _, want := range importDocs {
		isReadme := strings.HasPrefix(want, "README")
		if isReadme && readme {
			continue
		}
		e, ok := byName[strings.ToLower(want)]
		if !ok {
			continue
		}
		text, ok := readText(tree, e)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		if isReadme {
			readme = true
			imp.Description = describe(text)
		}
		if r := []rune(text); len(r) > maxImportFile {
			text = string(r[:maxImportFile]) + "\n\n[… truncated by Copperforge]"
		}
		section := fmt.Sprintf("\n## %s\n\n%s\n", e.Name, strings.TrimSpace(text))
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(section) > maxImportContext {
			break
		}
		b.WriteString(section)
		imp.Files = append(imp.Files, e.Name)
	}
	if len(imp.Files) > 0 {
		imp.Context = b.String()
	}
}

// readManifests reads the build and dependency files at the root of tree.
func readManifests(tree *object.Tree, imp *Imported) {
	byName := map[string]object.TreeEntry{}
	for _, e := range tree.Entries {
		if e.Mode.IsFile() {
			byName[strings.ToLower(e.Name)] = e
		}
	}
	var b strings.Builder
	for _, want := range manifestFiles {
		e, ok := byName[strings.ToLower(want)]
		if !ok {
			continue
		}
		text, ok := readText(tree, e)
		if !ok || strings.TrimSpace(text) == "" {
			continue
		}
		if r := []rune(text); len(r) > maxManifestFile {
			text = string(r[:maxManifestFile]) + "\n[… truncated by Copperforge]"
		}
		section := fmt.Sprintf("## %s\n\n%s\n\n", e.Name, strings.TrimSpace(text))
		if utf8.RuneCountInString(b.String())+utf8.RuneCountInString(section) > maxManifests {
			break
		}
		b.WriteString(section)
	}
	imp.Manifests = strings.TrimSpace(b.String())
}

// listTree records the file paths of tree, skipping vendored and generated
// directories, up to maxTreeEntries.
func listTree(tree *object.Tree, imp *Imported) {
	var paths []string
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		name, e, err := walker.Next()
		if err != nil {
			break // io.EOF, or a broken tree: list what was read
		}
		if !e.Mode.IsFile() || skippedPath(name) {
			continue
		}
		imp.TreeTotal++
		if len(paths) < maxTreeEntries {
			paths = append(paths, name)
		}
	}
	sort.Strings(paths)
	imp.Tree = paths
}

// skippedPath reports whether a path lies in a directory that says little
// about the project (dependencies, build output).
func skippedPath(p string) bool {
	for _, part := range strings.Split(p, "/") {
		switch part {
		case "node_modules", "vendor", ".git", "dist", "build", "target", "__pycache__", ".venv", "venv", ".next":
			return true
		}
	}
	return false
}

// readText returns a blob's content when it is valid UTF-8 text.
func readText(tree *object.Tree, e object.TreeEntry) (string, bool) {
	f, err := tree.TreeEntryFile(&e)
	if err != nil {
		return "", false
	}
	r, err := f.Reader()
	if err != nil {
		return "", false
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, 4*maxImportFile+1))
	if err != nil || !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", false
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n"), true
}

// describe returns the first prose paragraph of a README.
func describe(readme string) string {
	var para []string
	inFence := false
	for _, line := range strings.Split(readme, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if t == "" {
			if len(para) > 0 {
				break
			}
			continue
		}
		if strings.Trim(t, "=-~*_^") == "" {
			// Setext/reStructuredText underline: the lines above were a heading.
			para = nil
			continue
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "!") || strings.HasPrefix(t, "<") ||
			strings.HasPrefix(t, "|") || strings.HasPrefix(t, "[![") || strings.HasPrefix(t, ".. ") {
			if len(para) > 0 {
				break
			}
			continue
		}
		para = append(para, t)
	}
	d := strings.Join(para, " ")
	if r := []rune(d); len(r) > maxDescription {
		d = string(r[:maxDescription])
		if i := strings.LastIndex(d, " "); i > maxDescription/2 {
			d = d[:i]
		}
		d += "…"
	}
	return d
}

func shortHash(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}

// ReadDefault reads the same material as Import from Copperforge's own copy
// of the repository, without contacting the remote: the local default branch
// (which holds merges that are not pushed yet, issue #35), or the last
// fetched remote branch when there is no local one. It is used to refresh
// the project context after a merge (issue #78), so it also works for
// projects without a repository URL. A repository with neither branch is
// reported as Empty.
func (m *Manager) ReadDefault(ctx context.Context, p Project) (Imported, error) {
	return m.readDefault(ctx, p, false)
}

// ReadSandboxMaterial is ReadDefault plus BuildFiles, the material a Claude
// suggestion of sandbox settings needs (issue #98).
func (m *Manager) ReadSandboxMaterial(ctx context.Context, p Project) (Imported, error) {
	return m.readDefault(ctx, p, true)
}

func (m *Manager) readDefault(ctx context.Context, p Project, buildFiles bool) (Imported, error) {
	if err := ctx.Err(); err != nil {
		return Imported{}, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return Imported{}, err
	}
	imp := Imported{DefaultBranch: p.DefaultBranch}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(p.DefaultBranch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		ref, err = repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true)
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		imp.Empty = true
		return imp, nil
	}
	if err != nil {
		return imp, fmt.Errorf("read %s: %w", p.DefaultBranch, err)
	}
	commit, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return imp, fmt.Errorf("read commit: %w", err)
	}
	imp.Commit = commit.Hash.String()
	tree, err := commit.Tree()
	if err != nil {
		return imp, fmt.Errorf("read tree: %w", err)
	}
	readDocs(tree, &imp, p.Remote.URL)
	readManifests(tree, &imp)
	listTree(tree, &imp)
	if buildFiles {
		readBuildFiles(tree, &imp)
	}
	return imp, nil
}
