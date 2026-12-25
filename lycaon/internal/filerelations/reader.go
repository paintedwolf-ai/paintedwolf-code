// Package filerelations backs the root-database observed_files relation: the
// files and folders of the caller's checkout as they are on disk, whether or
// not Git or the project's history knows them.
package filerelations

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pathreads"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

const (
	maxEntries     = 50000
	maxHashedBytes = 256 << 20
	listBatch      = 1024
	repositoryDir  = ".git"
)

// ErrWorkBudget reports a read of more files or content than one read may take.
var ErrWorkBudget = fmt.Errorf("file relation work budget exceeded: %w", graph.ErrLimit)

// Config names the folder one root's relation reads.
type Config struct {
	RootID  string
	RootDir string
	// Unavailable means that the caller's own checkout cannot be read.
	Unavailable bool
	Visible     func(relPath string) bool
}

// Bind registers observed_files for one root.
func Bind(readers *recordrelations.Readers, cfg Config) {
	readers.ObservedFiles = cfg.read
}

func (c Config) read(ctx context.Context, req recordrelations.Request) ([]recordrelations.ObservedFilesRow, []recordrelations.Incomplete, error) {
	if id, ok := req.Equal["root_id"]; ok && id != any(c.RootID) {
		return nil, nil, nil
	}
	w := &walk{ctx: ctx, cfg: c, req: req}
	if c.Unavailable {
		return nil, w.gap(1), nil
	}
	root, err := fseffect.OpenReadRoot(c.RootDir)
	if err != nil {
		return nil, w.gap(1), ctx.Err()
	}
	defer func() { _ = root.Close() }()
	w.root = root
	if name, ok := req.Equal["path"]; ok {
		rel, _ := name.(string)
		err = w.named(rel)
	} else {
		err = w.folder(".")
	}
	if err != nil {
		return nil, nil, err
	}
	return w.rows, w.gap(w.unread), nil
}

// walk is one read. It announces each path before it looks at it, so a change
// after that is either in the rows or noticed.
type walk struct {
	ctx     context.Context
	cfg     Config
	req     recordrelations.Request
	root    *fseffect.ReadRoot
	rows    []recordrelations.ObservedFilesRow
	unread  int64
	entries int
	hashed  int64
}

func (w *walk) gap(count int64) []recordrelations.Incomplete {
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonLedgerUnavailable, Subject: w.cfg.RootID, Count: count}}
}

// follow announces rel and reports whether it exists.
func (w *walk) follow(kind pathreads.Kind, rel string) (bool, error) {
	err := pathreads.From(w.ctx).Exact(kind, filepath.Join(w.cfg.RootDir, filepath.FromSlash(rel)))
	if pathreads.Missing(err) {
		return false, nil
	}
	return err == nil, err
}

// named reads one path. The folders above it are followed too, because moving
// one moves the path without a change to the file. Below a missing name nothing
// can be followed, so its folder tells when it appears.
func (w *walk) named(rel string) error {
	if !fs.ValidPath(rel) || rel == "." || !w.cfg.Visible(rel) {
		return nil
	}
	for end := 0; end < len(rel); end++ {
		if next := strings.IndexByte(rel[end:], '/'); next >= 0 {
			end += next
		} else {
			end = len(rel)
		}
		part := rel[:end]
		exists, err := w.follow(pathreads.Entry, part)
		if err != nil {
			return err
		}
		if exists {
			st, err := w.root.Stat(filepath.FromSlash(part), false, nil)
			if err == nil && st.Mode&fs.ModeSymlink == 0 {
				continue
			}
		}
		// Only the folder tells about a new name and about a replaced link.
		if _, err := w.follow(pathreads.Listing, path.Dir(part)); err != nil {
			return err
		}
		if exists, err = w.follow(pathreads.Entry, part); err != nil {
			return err
		}
		if !exists {
			break
		}
	}
	st, err := w.root.Stat(filepath.FromSlash(rel), false, nil)
	if pathreads.Missing(err) {
		return nil
	}
	if err != nil {
		w.unread++
		return w.ctx.Err()
	}
	return w.add(rel, st.Mode)
}

// folder reads the entries of rel and of the folders below it that the
// statement's patterns can match. A repository's own files are left out;
// git_refs and git_status tell about them.
func (w *walk) folder(rel string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if exists, err := w.follow(pathreads.Listing, rel); err != nil || !exists {
		return err
	}
	entries, err := w.list(rel)
	if pathreads.Missing(err) {
		return nil
	}
	if errors.Is(err, ErrWorkBudget) {
		return err
	}
	if err != nil {
		w.unread++
		return w.ctx.Err()
	}
	for _, entry := range entries {
		child := path.Join(rel, entry.Name())
		if !utf8.ValidString(entry.Name()) || strings.Contains(entry.Name(), `\`) {
			w.unread++
			continue
		}
		if w.matches(child) && w.cfg.Visible(child) {
			if err := w.add(child, entry.Type()); err != nil {
				return err
			}
		}
		if entry.IsDir() && entry.Name() != repositoryDir && w.leadsTo(child+"/") {
			if err := w.folder(child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *walk) list(rel string) ([]fs.DirEntry, error) {
	dir, err := w.root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	var out []fs.DirEntry
	for {
		batch, err := dir.ReadDir(listBatch)
		out = append(out, batch...)
		if w.entries += len(batch); w.entries > maxEntries {
			return nil, ErrWorkBudget
		}
		if errors.Is(err, io.EOF) || err == nil && len(batch) == 0 {
			slices.SortFunc(out, func(a, b fs.DirEntry) int { return cmp.Compare(a.Name(), b.Name()) })
			return out, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// matches reports whether rel can satisfy every pattern. SQLite applies the
// whole pattern to the rows.
func (w *walk) matches(rel string) bool {
	return !slices.ContainsFunc(w.req.Patterns, func(p recordrelations.Pattern) bool {
		return !p.Starts(rel)
	})
}

func (w *walk) leadsTo(folder string) bool {
	return !slices.ContainsFunc(w.req.Patterns, func(p recordrelations.Pattern) bool {
		return !p.Starts(folder) && !p.Within(folder)
	})
}

// add appends the row of one entry. Size, mode and content are read only when
// the statement reads them. The folder does not tell about them, so the file is
// followed too.
func (w *walk) add(rel string, mode fs.FileMode) error {
	row := recordrelations.ObservedFilesRow{RootId: w.cfg.RootID, Path: rel, Kind: kindOf(mode)}
	wantsContent := w.req.Reads("content_sha256") && mode.IsRegular()
	if !wantsContent && !w.req.Reads("size") && !w.req.Reads("mode") {
		w.rows = append(w.rows, row)
		return nil
	}
	if mode&fs.ModeSymlink == 0 {
		if exists, err := w.follow(pathreads.Entry, rel); err != nil || !exists {
			return err
		}
	}
	st, err := w.root.Stat(filepath.FromSlash(rel), false, nil)
	if pathreads.Missing(err) {
		return nil
	}
	if err != nil {
		w.unread++
		return w.ctx.Err()
	}
	permissions := fmt.Sprintf("%04o", st.Mode.Perm())
	row.Kind, row.Mode = kindOf(st.Mode), &permissions
	if st.Mode.IsRegular() {
		row.Size = &st.Size
	}
	if wantsContent && st.Mode.IsRegular() {
		if row.ContentSha256, err = w.digest(rel, st.Size); err != nil {
			return err
		}
	}
	w.rows = append(w.rows, row)
	return nil
}

func (w *walk) digest(rel string, size int64) (*string, error) {
	if w.hashed += size; w.hashed > maxHashedBytes {
		return nil, ErrWorkBudget
	}
	file, err := w.root.Open(filepath.FromSlash(rel))
	if err != nil {
		w.unread++
		return nil, w.ctx.Err()
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, contextReader{w.ctx, io.LimitReader(file, maxHashedBytes)}); err != nil {
		w.unread++
		return nil, w.ctx.Err()
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	return &digest, nil
}

type contextReader struct {
	ctx  context.Context
	file io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(p)
}

func kindOf(mode fs.FileMode) string {
	switch {
	case mode.IsRegular():
		return "file"
	case mode.IsDir():
		return "directory"
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	default:
		return "other"
	}
}
