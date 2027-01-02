package recovery

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// entryWriter writes one checkpoint's entries into a view's Core and, for a materialized view, into
// its copied trees. It never writes or removes anything through a symbolic link.
type entryWriter struct {
	store       *checkpoint.Store
	core        *layeredfs.Core
	trees       map[string]*adapter.TreeWriter
	listed      map[layeredfs.QualifiedPath]bool
	linkSources map[string]layeredfs.QualifiedPath
}

func newEntryWriter(store *checkpoint.Store, view *adapter.PreparedView, entries []checkpoint.ManifestEntry) *entryWriter {
	w := &entryWriter{
		store: store, core: view.Core, trees: make(map[string]*adapter.TreeWriter),
		listed: make(map[layeredfs.QualifiedPath]bool, len(entries)), linkSources: make(map[string]layeredfs.QualifiedPath),
	}
	for _, e := range entries {
		w.listed[e.Path] = true
	}
	if view.Facts.PreparationKind != adapter.PreparationMaterialized {
		return w
	}
	for _, r := range view.Roots {
		if r.WorkspacePath == "" {
			continue
		}
		tree := adapter.NewTreeWriter(r.WorkspacePath)
		tree.Begin(func(rel string) bool { return w.listed[layeredfs.QualifiedPath{RootID: r.RootID, Rel: rel}] })
		w.trees[r.RootID] = tree
	}
	return w
}

// finish gives the copied folders their modes.
func (w *entryWriter) finish() error {
	var errs []error
	for _, tree := range w.trees {
		errs = append(errs, tree.Finish())
	}
	return errors.Join(errs...)
}

func isDeletion(e checkpoint.ManifestEntry) bool {
	return e.Deleted || e.Kind == layeredfs.EntryAbsent
}

func compareEntriesForReconstruction(a, b checkpoint.ManifestEntry) int {
	if order := adapter.CompareRebuildOrder(a.Path.Rel, isDeletion(a), b.Path.Rel, isDeletion(b)); order != 0 {
		return order
	}
	return strings.Compare(a.Path.RootID, b.Path.RootID)
}

func applySingleEntryToView(w *entryWriter, e checkpoint.ManifestEntry) error {
	content := sync.OnceValues(func() ([]byte, error) {
		raw, err := w.store.ReadBlob(e.Final.SHA256)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrMissingRetainedObject, err)
		}
		return raw, nil
	})
	return w.apply(e, content)
}

func (w *entryWriter) apply(e checkpoint.ManifestEntry, content func() ([]byte, error)) error {
	if err := w.applyToCore(e, content); err != nil {
		return err
	}
	tree := w.trees[e.Path.RootID]
	if tree == nil {
		return nil
	}
	entry := layeredfs.ParentEntry{Kind: layeredfs.EntryAbsent}
	if !isDeletion(e) {
		entry = layeredfs.ParentEntry{
			Kind: e.Kind, Mode: e.Final.Mode, ModTime: e.Final.ModTime, LinkTarget: e.Final.LinkTarget,
			LinkGroup: e.Final.HardLinkGroup, Xattrs: e.Final.Xattrs,
		}
	}
	if err := tree.Apply(e.Path.Rel, entry, content); err != nil {
		return fmt.Errorf("recovery: materialized %s: %w", e.Path.Rel, err)
	}
	return nil
}

func (w *entryWriter) applyToCore(e checkpoint.ManifestEntry, content func() ([]byte, error)) error {
	if isDeletion(e) {
		return w.removeFromCore(e.Path)
	}
	if err := ensureParentDirsInCore(w.core, e.Path); err != nil {
		return err
	}
	attr, err := w.core.Lstat(e.Path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("recovery: stat %s before write: %w", e.Path.Rel, err)
	}
	if err == nil && (e.DirectoryReplaced || attr.Kind != e.Kind || attr.Kind == layeredfs.EntrySymlink) {
		if err := clearEntryInCore(w.core, e.Path); err != nil {
			return err
		}
	}
	switch e.Kind {
	case layeredfs.EntryDirectory:
		err = w.writeFolder(e)
	case layeredfs.EntrySymlink:
		if _, err = w.core.Symlink(e.Final.LinkTarget, e.Path); err != nil {
			err = fmt.Errorf("recovery: symlink %s: %w", e.Path.Rel, err)
		}
	case layeredfs.EntryRegular:
		err = w.writeRegular(e, content)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	return w.writeAttributes(e)
}

// writeAttributes leaves an entry with exactly the recorded attributes, besides the system's own.
func (w *entryWriter) writeAttributes(e checkpoint.ManifestEntry) error {
	present, err := w.core.ListXattr(e.Path, true)
	if err != nil {
		return fmt.Errorf("recovery: list xattrs of %s: %w", e.Path.Rel, err)
	}
	for _, name := range present {
		if _, keep := e.Final.Xattrs[name]; keep || layeredfs.SystemXattr(name) {
			continue
		}
		if err := w.core.RemoveXattr(e.Path, name, true); err != nil {
			return fmt.Errorf("recovery: remove xattr %s from %s: %w", name, e.Path.Rel, err)
		}
	}
	for k, v := range e.Final.Xattrs {
		if err := w.core.SetXattr(e.Path, k, v, true); err != nil {
			return fmt.Errorf("recovery: set xattr %s on %s: %w", k, e.Path.Rel, err)
		}
	}
	return nil
}

// removeFromCore applies a recorded deletion. Where the project has since put a link above the path,
// the recorded file no longer exists and the same name leads into the link's target. The
// checkpoint's own entry for the link settles that; without one the deletion is refused.
func (w *entryWriter) removeFromCore(qp layeredfs.QualifiedPath) error {
	link, err := linkAboveInCore(w.core, qp)
	if err != nil {
		return err
	}
	if link == "" {
		return clearEntryInCore(w.core, qp)
	}
	if !w.listed[layeredfs.QualifiedPath{RootID: qp.RootID, Rel: link}] {
		return fmt.Errorf("recovery: remove %s: parent %s is a symlink", qp.Rel, link)
	}
	return nil
}

func (w *entryWriter) writeFolder(e checkpoint.ManifestEntry) error {
	mode := e.Final.Mode.Perm()
	attr, err := w.core.Mkdir(e.Path, mode)
	if errors.Is(err, fs.ErrExist) {
		attr, err = w.core.Lstat(e.Path)
	}
	if err != nil {
		return fmt.Errorf("recovery: mkdir %s: %w", e.Path.Rel, err)
	}
	return w.setMode(e.Path, attr, mode)
}

func (w *entryWriter) writeRegular(e checkpoint.ManifestEntry, content func() ([]byte, error)) error {
	if grp := e.Final.HardLinkGroup; grp != "" {
		if src, ok := w.linkSources[grp]; ok && src.RootID == e.Path.RootID {
			if err := clearEntryInCore(w.core, e.Path); err != nil {
				return err
			}
			if _, err := w.core.Link(src, e.Path); err != nil {
				return fmt.Errorf("recovery: link %s to %s: %w", src.Rel, e.Path.Rel, err)
			}
			return nil
		}
		w.linkSources[grp] = e.Path
	}
	raw, err := content()
	if err != nil {
		return err
	}
	mode := e.Final.Mode.Perm()
	attr, err := w.core.WriteFile(e.Path, raw, mode)
	if err != nil {
		return fmt.Errorf("recovery: write %s: %w", e.Path.Rel, err)
	}
	return w.setMode(e.Path, attr, mode)
}

// setMode records a mode that writing over an existing entry leaves as it was.
func (w *entryWriter) setMode(qp layeredfs.QualifiedPath, attr layeredfs.EntryAttr, mode fs.FileMode) error {
	if attr.Mode.Perm() == mode {
		return nil
	}
	if _, err := w.core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: &mode, NoFollow: true}); err != nil {
		return fmt.Errorf("recovery: set mode of %s: %w", qp.Rel, err)
	}
	return nil
}

func ensureParentDirsInCore(core *layeredfs.Core, qp layeredfs.QualifiedPath) error {
	for _, dir := range parentRels(qp.Rel) {
		qpDir := layeredfs.QualifiedPath{RootID: qp.RootID, Rel: dir}
		_, err := core.Mkdir(qpDir, 0o755)
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("recovery: ensure parent dir %s: %w", dir, err)
		}
		attr, err := core.Lstat(qpDir)
		if err != nil {
			return fmt.Errorf("recovery: stat parent dir %s: %w", dir, err)
		}
		if attr.Kind != layeredfs.EntryDirectory {
			return fmt.Errorf("recovery: ensure parent dir %s: %w", dir, syscall.ENOTDIR)
		}
	}
	return nil
}

// parentRels lists the folders above a root-relative path, outermost first.
func parentRels(rel string) []string {
	var out []string
	for i, r := range rel {
		if r == '/' {
			out = append(out, rel[:i])
		}
	}
	return out
}

// linkAboveInCore returns the outermost folder above qp that is a symlink in the view, or "".
func linkAboveInCore(core *layeredfs.Core, qp layeredfs.QualifiedPath) (string, error) {
	for _, dir := range parentRels(qp.Rel) {
		attr, err := core.Lstat(layeredfs.QualifiedPath{RootID: qp.RootID, Rel: dir})
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("recovery: stat parent %s: %w", dir, err)
		}
		if attr.Kind == layeredfs.EntrySymlink {
			return dir, nil
		}
	}
	return "", nil
}

func clearEntryInCore(core *layeredfs.Core, qp layeredfs.QualifiedPath) error {
	attr, err := core.Lstat(qp)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("recovery: stat %s before unlink: %w", qp.Rel, err)
	}
	if attr.Kind == layeredfs.EntryDirectory {
		entries, err := core.ReadDir(qp)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("recovery: list %s before unlink: %w", qp.Rel, err)
		}
		for _, child := range entries {
			childRel := child.Name
			if qp.Rel != "" && qp.Rel != "." {
				childRel = qp.Rel + "/" + child.Name
			}
			if err := clearEntryInCore(core, layeredfs.QualifiedPath{RootID: qp.RootID, Rel: childRel}); err != nil {
				return err
			}
		}
	}
	if err := core.Unlink(qp, attr.Kind == layeredfs.EntryDirectory); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("recovery: unlink %s: %w", qp.Rel, err)
	}
	return nil
}
