package recovery

import (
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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// entryWriter writes checkpoint entries into one view: into its Core, into the copied tree of a
// materialized view, or into both. It never writes or removes anything through a symbolic link.
type entryWriter struct {
	store *checkpoint.Store
	view  *adapter.PreparedView
	// core is nil when the view's Core already reads the checkpoint as a parent layer.
	core *layeredfs.Core
	// listed and linkSources describe the current checkpoint only.
	listed      map[layeredfs.QualifiedPath]bool
	linkSources map[string]layeredfs.QualifiedPath
	// folderModes holds the copied tree's restored folder modes by disk path. They are set last,
	// because a folder may be restored as read-only and still has to receive its files.
	folderModes map[string]fs.FileMode
}

func newEntryWriter(c *Coordinator, view *adapter.PreparedView, core *layeredfs.Core) *entryWriter {
	return &entryWriter{store: c.cfg.CheckpointStore, view: view, core: core, folderModes: make(map[string]fs.FileMode)}
}

// begin starts one checkpoint and returns its entries in the order they must be applied.
func (w *entryWriter) begin(m checkpoint.Manifest) []checkpoint.ManifestEntry {
	entries := slices.Clone(m.Entries)
	slices.SortFunc(entries, compareEntriesForReconstruction)
	w.linkSources = make(map[string]layeredfs.QualifiedPath)
	w.listed = make(map[layeredfs.QualifiedPath]bool, len(entries))
	for _, e := range entries {
		w.listed[e.Path] = true
	}
	return entries
}

// finish gives the copied folders their recorded modes, children before parents.
func (w *entryWriter) finish() error {
	paths := slices.Sorted(maps.Keys(w.folderModes))
	for _, path := range slices.Backward(paths) {
		if err := os.Chmod(path, w.folderModes[path]); err != nil {
			return fmt.Errorf("recovery: set mode of materialized folder %s: %w", path, err)
		}
	}
	return nil
}

func compareEntriesForReconstruction(a, b checkpoint.ManifestEntry) int {
	aDel := a.Deleted || a.Kind == layeredfs.EntryAbsent
	bDel := b.Deleted || b.Kind == layeredfs.EntryAbsent
	if aDel != bDel {
		if aDel {
			return -1
		}
		return 1
	}
	da := strings.Count(a.Path.Rel, "/")
	db := strings.Count(b.Path.Rel, "/")
	if aDel && da != db {
		return db - da
	}
	if da != db {
		return da - db
	}
	return strings.Compare(a.Path.RootID+":"+a.Path.Rel, b.Path.RootID+":"+b.Path.Rel)
}

func applySingleEntryToView(w *entryWriter, e checkpoint.ManifestEntry) error {
	matRoot, matPath := materializedRootForEntry(w.view, e.Path)
	if e.Deleted || e.Kind == layeredfs.EntryAbsent {
		return w.remove(e.Path, matRoot, matPath)
	}
	if err := w.ensureParents(e.Path, matRoot, matPath); err != nil {
		return err
	}
	if err := w.clearOtherKind(e, matPath); err != nil {
		return err
	}
	switch e.Kind {
	case layeredfs.EntryDirectory:
		if err := w.writeFolder(e, matPath); err != nil {
			return err
		}
	case layeredfs.EntrySymlink:
		if err := w.writeSymlink(e, matPath); err != nil {
			return err
		}
	case layeredfs.EntryRegular:
		if err := w.writeRegular(e, matPath); err != nil {
			return err
		}
	default:
	}
	if w.core == nil {
		return nil
	}
	for k, v := range e.Final.Xattrs {
		if err := w.core.SetXattr(e.Path, k, v, true); err != nil {
			return fmt.Errorf("recovery: set xattr %s on %s: %w", k, e.Path.Rel, err)
		}
	}
	return nil
}

// remove applies a recorded deletion. Where the project has since put a link above the path, the
// recorded file no longer exists and the same name leads into the link's target. If the checkpoint
// says itself what stands at the link's place, that entry settles it and there is nothing to
// remove here. Otherwise the deletion is refused.
func (w *entryWriter) remove(qp layeredfs.QualifiedPath, matRoot, matPath string) error {
	var coreLink, matLink string
	var err error
	if w.core != nil {
		if coreLink, err = linkAboveInCore(w.core, qp); err != nil {
			return err
		}
	}
	if matPath != "" {
		if matLink, err = adapter.LinkAbove(matRoot, qp.Rel); err != nil {
			return err
		}
	}
	for _, link := range []string{coreLink, matLink} {
		if link != "" && !w.listed[layeredfs.QualifiedPath{RootID: qp.RootID, Rel: link}] {
			return fmt.Errorf("recovery: remove %s: parent %s is a symlink", qp.Rel, link)
		}
	}
	if w.core != nil && coreLink == "" {
		if err := clearEntryInCore(w.core, qp); err != nil {
			return err
		}
	}
	if matPath != "" && matLink == "" {
		return w.removeOnDisk(qp, matPath)
	}
	return nil
}

// clearOtherKind removes what stands at an entry's path unless the entry can be written over it.
func (w *entryWriter) clearOtherKind(e checkpoint.ManifestEntry, matPath string) error {
	if w.core != nil {
		attr, err := w.core.Lstat(e.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("recovery: stat %s before write: %w", e.Path.Rel, err)
		}
		if err == nil && (e.DirectoryReplaced || attr.Kind != e.Kind || attr.Kind == layeredfs.EntrySymlink) {
			if err := clearEntryInCore(w.core, e.Path); err != nil {
				return err
			}
		}
	}
	if matPath == "" {
		return nil
	}
	if e.Kind == layeredfs.EntryDirectory && !e.DirectoryReplaced {
		if info, err := os.Lstat(matPath); err == nil && info.IsDir() {
			return nil
		}
	}
	return w.removeOnDisk(e.Path, matPath)
}

func (w *entryWriter) writeFolder(e checkpoint.ManifestEntry, matPath string) error {
	mode := e.Final.Mode.Perm()
	if mode == 0 {
		mode = 0o755
	}
	if w.core != nil {
		attr, err := w.core.Mkdir(e.Path, mode)
		if errors.Is(err, fs.ErrExist) {
			attr, err = w.core.Lstat(e.Path)
		}
		if err != nil {
			return fmt.Errorf("recovery: mkdir %s: %w", e.Path.Rel, err)
		}
		if err := w.setCoreMode(e.Path, attr, mode); err != nil {
			return err
		}
	}
	if matPath != "" {
		if err := os.MkdirAll(matPath, mode|0o700); err != nil {
			return fmt.Errorf("recovery: mkdir materialized %s: %w", e.Path.Rel, err)
		}
		w.folderModes[matPath] = mode
	}
	return nil
}

func (w *entryWriter) writeSymlink(e checkpoint.ManifestEntry, matPath string) error {
	if w.core != nil {
		if _, err := w.core.Symlink(e.Final.LinkTarget, e.Path); err != nil {
			return fmt.Errorf("recovery: symlink %s: %w", e.Path.Rel, err)
		}
	}
	if matPath != "" {
		if err := os.Symlink(e.Final.LinkTarget, matPath); err != nil {
			return fmt.Errorf("recovery: create materialized symlink %s: %w", e.Path.Rel, err)
		}
	}
	return nil
}

func (w *entryWriter) writeRegular(e checkpoint.ManifestEntry, matPath string) error {
	if grp := e.Final.HardLinkGroup; grp != "" {
		if src, ok := w.linkSources[grp]; ok && src.RootID == e.Path.RootID {
			return w.writeHardLink(src, e.Path, matPath)
		}
		w.linkSources[grp] = e.Path
	}
	raw, err := w.store.ReadBlob(e.Final.SHA256)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMissingRetainedObject, err)
	}
	mode := e.Final.Mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	if w.core != nil {
		attr, err := w.core.WriteFile(e.Path, raw, mode)
		if err != nil {
			return fmt.Errorf("recovery: write %s: %w", e.Path.Rel, err)
		}
		if err := w.setCoreMode(e.Path, attr, mode); err != nil {
			return err
		}
	}
	if matPath != "" {
		if err := os.WriteFile(matPath, raw, mode); err != nil {
			return fmt.Errorf("recovery: write materialized %s: %w", e.Path.Rel, err)
		}
		// The process umask may have dropped bits from a new file.
		if err := os.Chmod(matPath, mode); err != nil {
			return fmt.Errorf("recovery: set mode of materialized %s: %w", e.Path.Rel, err)
		}
	}
	return nil
}

func (w *entryWriter) writeHardLink(src, dst layeredfs.QualifiedPath, matPath string) error {
	if w.core != nil {
		if err := clearEntryInCore(w.core, dst); err != nil {
			return err
		}
		if _, err := w.core.Link(src, dst); err != nil {
			return fmt.Errorf("recovery: link %s to %s: %w", src.Rel, dst.Rel, err)
		}
	}
	if matPath != "" {
		_, srcMat := materializedRootForEntry(w.view, src)
		if err := os.Link(srcMat, matPath); err != nil {
			return fmt.Errorf("recovery: link materialized %s to %s: %w", src.Rel, dst.Rel, err)
		}
	}
	return nil
}

// setCoreMode records a mode that writing over an existing entry leaves as it was.
func (w *entryWriter) setCoreMode(qp layeredfs.QualifiedPath, attr layeredfs.EntryAttr, mode fs.FileMode) error {
	if attr.Mode.Perm() == mode {
		return nil
	}
	if _, err := w.core.SetAttr(qp, layeredfs.SetAttrRequest{Mode: &mode, NoFollow: true}); err != nil {
		return fmt.Errorf("recovery: set mode of %s: %w", qp.Rel, err)
	}
	return nil
}

func (w *entryWriter) removeOnDisk(qp layeredfs.QualifiedPath, matPath string) error {
	if err := os.RemoveAll(matPath); err != nil && !errors.Is(err, syscall.ENOTDIR) {
		return fmt.Errorf("recovery: remove materialized %s: %w", qp.Rel, err)
	}
	below := matPath + string(filepath.Separator)
	maps.DeleteFunc(w.folderModes, func(path string, _ fs.FileMode) bool {
		return path == matPath || strings.HasPrefix(path, below)
	})
	return nil
}

func (w *entryWriter) ensureParents(qp layeredfs.QualifiedPath, matRoot, matPath string) error {
	if w.core != nil {
		if err := ensureParentDirsInCore(w.core, qp); err != nil {
			return err
		}
	}
	if matPath == "" {
		return nil
	}
	link, err := adapter.LinkAbove(matRoot, qp.Rel)
	if err != nil {
		return err
	}
	if link != "" {
		return fmt.Errorf("recovery: write %s: materialized parent %s is a symlink", qp.Rel, link)
	}
	if err := os.MkdirAll(filepath.Dir(matPath), 0o755); err != nil {
		return fmt.Errorf("recovery: ensure materialized parent dir of %s: %w", qp.Rel, err)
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

func materializedRootForEntry(view *adapter.PreparedView, qp layeredfs.QualifiedPath) (string, string) {
	if view == nil || view.Facts.PreparationKind != adapter.PreparationMaterialized {
		return "", ""
	}
	for _, r := range view.Roots {
		if r.RootID == qp.RootID && r.WorkspacePath != "" {
			return r.WorkspacePath, filepath.Join(r.WorkspacePath, filepath.FromSlash(qp.Rel))
		}
	}
	return "", ""
}
