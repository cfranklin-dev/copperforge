package gitrepo

import (
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Limits for EnvExamples (issue #185).
const (
	maxEnvExamples     = 10
	maxEnvExampleDepth = 3 // directories below the root, for repositories with several apps
)

var envExampleNames = []string{".env.example", ".env.sample", ".env.template", ".env.dist", "env.example"}

// EnvExamples reads the example .env files on the tip of the default
// branch (see DefaultTip), the root's first. With wait unset it returns
// ErrBusy while a run or merge holds the repository, like ReadDocs.
func (m *Manager) EnvExamples(projectID int64, branch string, wait bool) ([]DocFile, error) {
	if err := validDefault(branch); err != nil {
		return nil, err
	}
	if wait {
		defer m.lock(projectID)()
	} else {
		unlock, ok := m.tryLock(projectID)
		if !ok {
			return nil, ErrBusy
		}
		defer unlock()
	}
	repo, h, err := m.defaultTip(projectID, branch)
	if err != nil || h.IsZero() {
		return nil, err
	}
	c, err := repo.CommitObject(h)
	if err != nil {
		return nil, err
	}
	root, err := c.Tree()
	if err != nil {
		return nil, err
	}
	var out []DocFile
	type dir struct {
		tree *object.Tree
		path string
	}
	level := []dir{{root, ""}}
	for depth := 0; depth <= maxEnvExampleDepth; depth++ {
		var next []dir
		for _, d := range level {
			for _, e := range d.tree.Entries {
				p := d.path + e.Name
				switch {
				case len(out) == maxEnvExamples:
					return out, nil
				case e.Mode == filemode.Dir:
					if depth == maxEnvExampleDepth || skippedPath(p) || strings.HasPrefix(p+"/", RecordsDir) {
						continue
					}
					t, err := repo.TreeObject(e.Hash)
					if err != nil {
						return nil, err
					}
					next = append(next, dir{t, p + "/"})
				case (e.Mode == filemode.Regular || e.Mode == filemode.Executable) && slices.Contains(envExampleNames, strings.ToLower(e.Name)):
					text, ok := readPath(root, p)
					if !ok {
						continue
					}
					out = append(out, DocFile{Path: p, Content: []byte(text)})
				}
			}
		}
		level = next
	}
	return out, nil
}

// SkippedPath reports whether a path lies in a directory of dependencies or
// build output.
func SkippedPath(p string) bool { return skippedPath(p) }
