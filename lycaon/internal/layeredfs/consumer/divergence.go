package consumer

import (
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// ErrCheckpointNotConfigured reports a checkpoint asked of an engine without a store.
var ErrCheckpointNotConfigured = errors.New("consumer: checkpoint store is not configured")

// DivergenceKind classifies a private worker change relative to the underlying source.
type DivergenceKind string

const (
	DivergenceAdded       DivergenceKind = "added"
	DivergenceModified    DivergenceKind = "modified"
	DivergenceDeleted     DivergenceKind = "deleted"
	DivergenceRenamed     DivergenceKind = "renamed"
	DivergenceReplacedDir DivergenceKind = "replaced_dir"
)

// DivergenceEntry describes one logical change in a worker view or published checkpoint.
type DivergenceEntry struct {
	Path         layeredfs.QualifiedPath
	PreviousPath *layeredfs.QualifiedPath
	Kind         DivergenceKind
	EntryKind    layeredfs.EntryKind
}

// Divergence lists the logical changes in path order: those of the live view,
// or with a checkpoint those it published.
func (e *Engine) Divergence(checkpointID string) ([]DivergenceEntry, error) {
	var changes []layeredfs.ChangeEntry
	var err error
	if checkpointID = strings.TrimSpace(checkpointID); checkpointID != "" {
		changes, err = e.publishedChanges(checkpointID)
	} else if e.view.Core != nil {
		changes, err = e.view.Core.EnumerateChanges(true)
	}
	if err != nil {
		return nil, err
	}
	// A move has a source only when that name is absent in the same snapshot.
	absent := map[layeredfs.QualifiedPath]struct{}{}
	for _, ch := range changes {
		if ch.Deleted && ch.LogicalChange && !sandbox.OmitWorkerPath(ch.Path.Rel) {
			absent[ch.Path] = struct{}{}
		}
	}
	var out []DivergenceEntry
	for _, ch := range changes {
		if ch.LogicalChange && !sandbox.OmitWorkerPath(ch.Path.Rel) {
			out = append(out, classifyDivergence(ch, absent))
		}
	}
	slices.SortFunc(out, func(a, b DivergenceEntry) int {
		if byRoot := strings.Compare(a.Path.RootID, b.Path.RootID); byRoot != 0 {
			return byRoot
		}
		return strings.Compare(a.Path.Rel, b.Path.Rel)
	})
	return out, nil
}

// publishedChanges reads no file content; whoever reads one verifies it then.
func (e *Engine) publishedChanges(checkpointID string) ([]layeredfs.ChangeEntry, error) {
	if e.checkpoints == nil {
		return nil, ErrCheckpointNotConfigured
	}
	manifest, err := e.checkpoints.ReadManifest(checkpointID)
	if err != nil {
		return nil, err
	}
	changes := make([]layeredfs.ChangeEntry, 0, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		changes = append(changes, layeredfs.ChangeEntry{
			Path: entry.Path, Kind: entry.Kind, Deleted: entry.Deleted, LogicalChange: true,
			ContentChanged: entry.ContentChanged, MetadataChanged: entry.MetadataChanged,
			DirectoryReplaced: entry.DirectoryReplaced, Base: entry.Base, Final: entry.Final,
		})
	}
	return changes, nil
}

func classifyDivergence(ch layeredfs.ChangeEntry, absent map[layeredfs.QualifiedPath]struct{}) DivergenceEntry {
	out := DivergenceEntry{
		Path: ch.Path, Kind: DivergenceModified,
		EntryKind: layeredfs.ObservedKind(ch.Kind, ch.Base.Kind, ch.Deleted),
	}
	if _, gone := absent[ch.Origin]; gone && !ch.Deleted {
		out.PreviousPath = &ch.Origin
	}
	switch {
	case ch.Deleted || ch.Kind == layeredfs.EntryAbsent:
		out.Kind = DivergenceDeleted
	case out.PreviousPath != nil:
		out.Kind = DivergenceRenamed
	case ch.DirectoryReplaced || (ch.Base.Kind == layeredfs.EntryDirectory && ch.Kind != layeredfs.EntryDirectory):
		out.Kind = DivergenceReplacedDir
	case ch.Base.Kind == layeredfs.EntryAbsent:
		out.Kind = DivergenceAdded
	}
	return out
}

// DivergenceChanges preserves the journal's rename source when it is known.
func (e *Engine) DivergenceChanges() ([]layeredfs.PathChange, error) {
	entries, err := e.Divergence("")
	if err != nil {
		return nil, err
	}
	changes := make([]layeredfs.PathChange, 0, len(entries))
	for _, d := range entries {
		changes = append(changes, layeredfs.PathChange{
			Path: d.Path, PreviousPath: d.PreviousPath, Kind: d.EntryKind, Deleted: d.Kind == DivergenceDeleted, Added: d.Kind == DivergenceAdded,
		})
	}
	return changes, nil
}
