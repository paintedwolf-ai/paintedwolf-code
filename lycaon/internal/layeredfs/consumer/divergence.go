package consumer

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// Divergence lists the changed entries of the live view, or of a checkpoint
// when checkpointID is set, without walking the untouched base.
func (e *Engine) Divergence(checkpointID string) ([]DivergenceEntry, error) {
	var entries []DivergenceEntry
	if checkpointID = strings.TrimSpace(checkpointID); checkpointID != "" {
		if e.ckptStore == nil {
			return nil, ErrCheckpointNotConfigured
		}
		manifest, err := e.ckptStore.LoadManifest(checkpointID)
		if err != nil {
			return nil, err
		}
		for _, entry := range manifest.Entries {
			entries = append(entries, DivergenceEntry{
				Path:      entry.Path,
				Kind:      divergenceKind(entry.Kind, entry.Base.Kind, entry.Deleted, entry.DirectoryReplaced),
				EntryKind: entry.Kind,
			})
		}
	} else {
		changes, err := e.core.EnumerateChanges(false)
		if err != nil {
			return nil, err
		}
		renameOrigins := make(map[layeredfs.QualifiedPath]layeredfs.QualifiedPath)
		for _, op := range e.core.JournalOperations() {
			if (op.Kind == layeredfs.JournalOpRename || op.Kind == layeredfs.JournalOpRenameOver) && op.SourcePath != nil {
				renameOrigins[op.Path] = *op.SourcePath
			}
		}
		for _, change := range changes {
			if !change.LogicalChange && !change.Deleted && !change.DirectoryReplaced {
				continue
			}
			entry := DivergenceEntry{
				Path:      change.Path,
				Kind:      divergenceKind(change.Kind, change.Base.Kind, change.Deleted, change.DirectoryReplaced),
				EntryKind: change.Kind,
			}
			if origin, renamed := renameOrigins[change.Path]; renamed {
				entry.Kind, entry.PreviousPath = DivergenceRenamed, &origin
			}
			entries = append(entries, entry)
		}
	}
	entries = slices.DeleteFunc(entries, func(entry DivergenceEntry) bool {
		return IsInternalStoragePath(entry.Path.Rel)
	})
	slices.SortStableFunc(entries, func(a, b DivergenceEntry) int {
		return cmp.Or(cmp.Compare(a.Path.RootID, b.Path.RootID), cmp.Compare(a.Path.Rel, b.Path.Rel))
	})
	return entries, nil
}

// DivergenceRelativePaths returns the live view's changed paths in order,
// including the old path of a rename, prefixed by root in a multi-root view.
func (e *Engine) DivergenceRelativePaths() ([]string, error) {
	entries, err := e.Divergence("")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	add := func(qp layeredfs.QualifiedPath) {
		if qp.Rel == "" || qp.Rel == "." || IsInternalStoragePath(qp.Rel) {
			return
		}
		rel := qp.Rel
		if e.multiRoot && qp.RootID != "" {
			rel = qp.RootID + "/" + qp.Rel
		}
		out = append(out, rel)
	}
	for _, entry := range entries {
		if entry.PreviousPath != nil {
			add(*entry.PreviousPath)
		}
		add(entry.Path)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func divergenceKind(now, base layeredfs.EntryKind, deleted, directoryReplaced bool) DivergenceKind {
	switch {
	case deleted || now == layeredfs.EntryAbsent:
		return DivergenceDeleted
	case directoryReplaced || (base == layeredfs.EntryDirectory && now != layeredfs.EntryDirectory):
		return DivergenceReplacedDir
	case base == layeredfs.EntryAbsent:
		return DivergenceAdded
	default:
		return DivergenceModified
	}
}
