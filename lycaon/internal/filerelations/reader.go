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
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/fseffect"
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
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonFileUnreadable, Subject: w.cfg.RootID, Count: count}}
}

// follow announces rel and reports whether it exists.
func (w *walk) follow(rel string) (bool, error) {
	err := recordrelations.Follow(w.ctx, filepath.Join(w.cfg.RootDir, filepath.FromSlash(rel)))
	if missing(err) {
		return false, nil
	}
	return err == nil, err
}

func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// named reads one path. The folders above it are followed too, because moving
// one moves the path without a change to the file. Below a missing name nothing
// can be followed, so its folder tells when it appears.
func (w *walk) named(rel string) error {
	if !fs.ValidPath(rel) || rel == "." || strings.Contains(rel, "\\") {
		return nil
	}
	part := "."
	for name := range strings.SplitSeq(rel, "/") {
		parent := part
		part = path.Join(parent, name)
		if !w.cfg.Visible(part) || name == repositoryDir && part != rel {
			return nil
		}
		st, err := w.root.Stat(filepath.FromSlash(part), false, nil)
		if missing(err) || err == nil && st.Mode&fs.ModeSymlink != 0 {
			if _, err := w.follow(parent); err != nil {
				return err
			}
			st, err = w.root.Stat(filepath.FromSlash(part), false, nil)
		}
		if missing(err) {
			return nil
		}
		if err != nil {
			w.unread++
			return w.ctx.Err()
		}
		if st.Mode&fs.ModeSymlink == 0 {
			exists, err := w.follow(part)
			if err != nil {
				return err
			}
			if !exists {
				// It went away since, so its folder tells when it comes back.
				if _, err := w.follow(parent); err != nil {
					return err
				}
				if exists, err = w.follow(part); err != nil || !exists {
					return err
				}
			}
		}
		if part == rel {
			return w.add(rel, st.Mode)
		}
		if !st.Mode.IsDir() {
			return nil
		}
	}
	return nil
}

// folder reads the entries of rel and of the folders below it that the
// statement's patterns can match. A repository's own files are left out;
// git_refs and git_status tell about them.
func (w *walk) folder(rel string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if exists, err := w.follow(rel); err != nil || !exists {
		return err
	}
	entries, err := w.list(rel)
	if missing(err) {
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
		if w.matches(child) {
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
		for _, entry := range batch {
			if !w.cfg.Visible(path.Join(rel, entry.Name())) {
				continue
			}
			w.entries++
			if w.entries > maxEntries {
				return nil, ErrWorkBudget
			}
			out = append(out, entry)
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
		if exists, err := w.follow(rel); err != nil || !exists {
			return err
		}
	}
	st, err := w.root.Stat(filepath.FromSlash(rel), false, nil)
	if missing(err) {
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
		if err := w.digest(rel, &row); err != nil {
			if errors.Is(err, ErrWorkBudget) {
				return err
			}
			w.unread++
			return w.ctx.Err()
		}
	}
	w.rows = append(w.rows, row)
	return nil
}

func (w *walk) digest(rel string, row *recordrelations.ObservedFilesRow) error {
	name := filepath.FromSlash(rel)
	file, _, err := w.root.OpenCanonicalFile(name)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	before, err := file.Stat()
	if err != nil {
		return err
	}
	return w.hashOpened(name, before, file, row)
}

// hashOpened charges the bytes read, then checks that the opened version
// still owns this name before exposing its size and digest together.
func (w *walk) hashOpened(name string, before fs.FileInfo, file io.Reader, row *recordrelations.ObservedFilesRow) error {
	hash := sha256.New()
	n, err := io.Copy(hash, contextReader{w.ctx, io.LimitReader(file, maxHashedBytes-w.hashed+1)})
	w.hashed += n
	if w.hashed > maxHashedBytes {
		return ErrWorkBudget
	}
	if err != nil {
		return err
	}
	current, _, err := w.root.OpenCanonicalFile(name)
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	after, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || n != before.Size() || n != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode() {
		return fseffect.ErrPredicateChanged
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	mode := fmt.Sprintf("%04o", before.Mode().Perm())
	row.Size, row.Mode, row.ContentSha256 = &n, &mode, &digest
	return nil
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
