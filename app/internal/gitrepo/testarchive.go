package gitrepo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"copperforge/internal/store"
)

// TestArchive returns a gzipped tar of the files the run step sees (its
// base commit with the run's pending changes on top, without .agentflow/)
// under workspace/, a file "deleted" listing the paths the run deleted
// (one per line), and the extra files at the top level. Test containers
// (issue #165) are filled from it; it never touches a branch.
func (w *RunWorkspace) TestArchive(ctx context.Context, extra map[string][]byte) ([]byte, error) {
	pend, err := w.pending(ctx)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	now := time.Now().UTC()
	var total int64
	write := func(name string, mode int64, data []byte, link string) error {
		hdr := &tar.Header{Name: name, Mode: mode, ModTime: now, Format: tar.FormatPAX, Typeflag: tar.TypeReg, Size: int64(len(data))}
		if link != "" {
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeSymlink, link, 0
		}
		if total += int64(len(data)); total > MaxArchiveBytes {
			return ErrArchiveTooLarge
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(data)
		return err
	}
	links := map[string]bool{}
	if w.commit != "" {
		if err := w.writeBase(ctx, pend, links, write); err != nil {
			return nil, err
		}
	}
	var deleted []string
	paths := make([]string, 0, len(pend))
	for p := range pend {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		c := pend[p]
		if strings.HasPrefix(p+"/", RecordsDir) {
			continue
		}
		if c.Deleted {
			deleted = append(deleted, p)
			continue
		}
		if beneathLink(p, links) {
			continue // the files are extracted on the node: never through a symlink
		}
		if err := write("workspace/"+p, 0o644, []byte(c.Content), ""); err != nil {
			return nil, err
		}
	}
	list := strings.Join(deleted, "\n")
	if list != "" {
		list += "\n"
	}
	if err := write("deleted", 0o644, []byte(list), ""); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(extra))
	for n := range extra {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := write(n, 0o644, extra[n], ""); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeBase writes the base commit's files that no pending change replaces
// or deletes (a pending change at a path keeps the file's executable bit).
func (w *RunWorkspace) writeBase(ctx context.Context, pend map[string]store.RunChange, links map[string]bool, write func(name string, mode int64, data []byte, link string) error) error {
	repo, c, err := w.rec.repos.commitAt(w.proj.ID, w.commit)
	if err != nil {
		return err
	}
	tree, err := c.Tree()
	if err != nil {
		return err
	}
	walker := object.NewTreeWalker(tree, true, nil)
	defer walker.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, entry, err := walker.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if strings.HasPrefix(name+"/", RecordsDir) {
			continue
		}
		var mode int64
		switch entry.Mode {
		case filemode.Regular, filemode.Deprecated:
			mode = 0o644
		case filemode.Executable:
			mode = 0o755
		case filemode.Symlink:
			mode = 0o777
		default:
			continue // directories (walked into) and submodules
		}
		if ch, ok := pend[name]; ok {
			if !ch.Deleted && mode == 0o755 {
				if err := write("workspace/"+name, mode, []byte(ch.Content), ""); err != nil {
					return err
				}
				delete(pend, name)
			}
			continue
		}
		blob, err := repo.BlobObject(entry.Hash)
		if err != nil {
			return err
		}
		if blob.Size > MaxArchiveBytes {
			return ErrArchiveTooLarge
		}
		data, err := blobBytes(blob)
		if err != nil {
			return err
		}
		if mode == 0o777 {
			links[name] = true
			err = write("workspace/"+name, mode, nil, string(data))
		} else {
			err = write("workspace/"+name, mode, data, "")
		}
		if err != nil {
			return err
		}
	}
}

// beneathLink reports whether a path or one of its parents is a symlink.
func beneathLink(p string, links map[string]bool) bool {
	for {
		if links[p] {
			return true
		}
		i := strings.LastIndex(p, "/")
		if i < 0 {
			return false
		}
		p = p[:i]
	}
}
