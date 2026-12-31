package adapter

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// TreeWriter writes checkpoint entries into one root of a copied tree. It is the only code that
// does: preparation uses it for a parent chain, recovery for the worker's own checkpoint. It never
// writes or removes anything through a symbolic link.
type TreeWriter struct {
	root string
	// listed and linkSources describe the current checkpoint only.
	listed      func(rel string) bool
	linkSources map[string]string
	// folderModes holds the modes to give folders at the end. A folder may be read-only, before the
	// checkpoint or because of it, and still has to give up and receive its files.
	folderModes map[string]fs.FileMode
}

// NewTreeWriter writes into the copied tree at root.
func NewTreeWriter(root string) *TreeWriter {
	return &TreeWriter{root: root, folderModes: make(map[string]fs.FileMode)}
}

// Begin starts one checkpoint. listed reports whether it has an entry of its own for a path.
func (w *TreeWriter) Begin(listed func(rel string) bool) {
	w.listed, w.linkSources = listed, make(map[string]string)
}

// CompareRebuildOrder orders a checkpoint's entries for writing: deletions first and deepest first,
// then folders before what they hold.
func CompareRebuildOrder(aRel string, aAbsent bool, bRel string, bAbsent bool) int {
	if aAbsent != bAbsent {
		if aAbsent {
			return -1
		}
		return 1
	}
	depth := cmp.Compare(strings.Count(aRel, "/"), strings.Count(bRel, "/"))
	if aAbsent {
		depth = -depth
	}
	return cmp.Or(depth, strings.Compare(aRel, bRel))
}

// Apply writes one entry. content is read only for a regular file.
func (w *TreeWriter) Apply(rel string, e layeredfs.ParentEntry, content func() ([]byte, error)) error {
	absent := e.Kind == layeredfs.EntryAbsent
	link, found, err := w.openParents(rel, !absent)
	if err != nil {
		return err
	}
	if absent {
		// Below a link the recorded file no longer exists, and its name leads into the link's target.
		// The checkpoint's own entry for the link settles that; without one the deletion is refused.
		if link != "" && !w.listed(link) {
			return fmt.Errorf("remove %s from copied tree: parent %s is a symlink", rel, link)
		}
		if link != "" || !found {
			return nil
		}
		return w.remove(rel)
	}
	if link != "" {
		return fmt.Errorf("write %s to copied tree: parent %s is a symlink", rel, link)
	}
	if e.Kind == layeredfs.EntryDirectory {
		return w.writeFolder(rel, e)
	}
	if err := w.remove(rel); err != nil {
		return err
	}
	switch e.Kind {
	case layeredfs.EntrySymlink:
		if err := os.Symlink(e.LinkTarget, w.path(rel)); err != nil {
			return err
		}
		// Linux refuses user attributes on a link.
		if err := writePathXattrs(w.path(rel), e.Xattrs); err != nil && !errors.Is(err, syscall.EPERM) {
			return err
		}
		return nil
	case layeredfs.EntryRegular:
		return w.writeRegular(rel, e, content)
	default:
		return nil
	}
}

// Finish gives the folders their modes, children before parents.
func (w *TreeWriter) Finish() error {
	for _, rel := range slices.Backward(slices.Sorted(maps.Keys(w.folderModes))) {
		if err := chmodPath(w.path(rel), w.folderModes[rel]); err != nil {
			return err
		}
	}
	return nil
}

func (w *TreeWriter) path(rel string) string {
	return filepath.Join(w.root, filepath.FromSlash(rel))
}

// openParents makes the folders above rel usable, and makes missing ones when create is set. It
// stops at the outermost symbolic link and returns it. found is false when a folder is missing.
func (w *TreeWriter) openParents(rel string, create bool) (link string, found bool, err error) {
	if err := w.openFolder(""); err != nil {
		return "", false, err
	}
	for i, r := range rel {
		if r != '/' {
			continue
		}
		dir := rel[:i]
		info, err := os.Lstat(w.path(dir))
		switch {
		case errors.Is(err, fs.ErrNotExist) && create:
			if err := os.Mkdir(w.path(dir), 0o755); err != nil {
				return "", false, err
			}
			continue
		case errors.Is(err, fs.ErrNotExist):
			return "", false, nil
		case err != nil:
			return "", false, err
		case info.Mode()&fs.ModeSymlink != 0:
			return dir, true, nil
		case !info.IsDir() && create:
			return "", false, fmt.Errorf("parent %s in copied tree: %w", dir, syscall.ENOTDIR)
		case !info.IsDir():
			return "", false, nil
		}
		if err := w.openFolder(dir); err != nil {
			return "", false, err
		}
	}
	return "", true, nil
}

// openFolder lets the owner change a folder until Finish, which gives it its mode back.
func (w *TreeWriter) openFolder(rel string) error {
	info, err := os.Lstat(w.path(rel))
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode&0o700 == 0o700 {
		return nil
	}
	if _, ok := w.folderModes[rel]; !ok {
		w.folderModes[rel] = mode
	}
	return chmodPath(w.path(rel), mode|0o700)
}

func (w *TreeWriter) remove(rel string) error {
	if !filepath.IsLocal(rel) || filepath.Clean(rel) == "." {
		return fmt.Errorf("remove %q from copied tree: not an entry below its root", rel)
	}
	if err := RemoveAllForceWritable(w.path(rel)); err != nil {
		return err
	}
	maps.DeleteFunc(w.folderModes, func(dir string, _ fs.FileMode) bool {
		return dir == rel || strings.HasPrefix(dir, rel+"/")
	})
	return nil
}

func (w *TreeWriter) writeFolder(rel string, e layeredfs.ParentEntry) error {
	info, err := os.Lstat(w.path(rel))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil || !info.IsDir() {
		if err := w.remove(rel); err != nil {
			return err
		}
		if err := os.Mkdir(w.path(rel), 0o700); err != nil {
			return err
		}
	}
	mode := e.Mode.Perm()
	if mode == 0 {
		mode = 0o755
	}
	w.folderModes[rel] = mode
	if err := w.openFolder(rel); err != nil {
		return err
	}
	return writePathXattrs(w.path(rel), e.Xattrs)
}

func (w *TreeWriter) writeRegular(rel string, e layeredfs.ParentEntry, content func() ([]byte, error)) error {
	if e.LinkGroup != "" {
		if src, ok := w.linkSources[e.LinkGroup]; ok {
			return os.Link(w.path(src), w.path(rel))
		}
		w.linkSources[e.LinkGroup] = rel
	}
	raw, err := content()
	if err != nil {
		return err
	}
	// Attributes need a writable file, so the mode comes after them.
	if err := os.WriteFile(w.path(rel), raw, 0o600); err != nil {
		return err
	}
	if err := writePathXattrs(w.path(rel), e.Xattrs); err != nil {
		return err
	}
	mode := e.Mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := chmodPath(w.path(rel), mode); err != nil {
		return err
	}
	if e.ModTime.IsZero() {
		return nil
	}
	return os.Chtimes(w.path(rel), e.ModTime, e.ModTime)
}
