package pythondocuments

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// ExpectedRevisions follows what one settlement's own steps change, so a later
// step on the same target, or on the folder that holds it, expects that change
// and still refuses anyone else's.
type ExpectedRevisions struct {
	known       map[string]DocumentRevision
	store       DocumentStore
	overlay     *OverlayAdapter
	directories map[string]StagedFileMutation
}

// ExpectRevisions prepares the steps in mutations, continuing from known.
func ExpectRevisions(store DocumentStore, overlay *OverlayAdapter, mutations []StagedFileMutation, known map[string]DocumentRevision) *ExpectedRevisions {
	e := &ExpectedRevisions{known: maps.Clone(known), store: store, overlay: overlay, directories: make(map[string]StagedFileMutation)}
	if e.known == nil {
		e.known = make(map[string]DocumentRevision)
	}
	for _, m := range mutations {
		if m.IsDir && m.Operation == opSetTimes {
			e.directories[e.key(m.Target)] = m
		}
	}
	return e
}

// key folds names the way the workspace root does.
func (e *ExpectedRevisions) key(target pythonruntime.CanonicalTarget) string {
	k := CanonicalKeyOf(target)
	if e.overlay != nil {
		k = e.overlay.pins.keyOf(target)
	}
	return CanonicalTargetKey(pythonruntime.CanonicalTarget{Namespace: k.Namespace, RootID: k.RootID, Branch: k.Branch, RelPath: k.RelPath})
}

func (e *ExpectedRevisions) base(target pythonruntime.CanonicalTarget, pinned DocumentRevision) DocumentRevision {
	if known, ok := e.known[e.key(target)]; ok {
		return known
	}
	return pinned
}

// Landing is one step's effect on what later steps must expect.
type Landing struct {
	expected *ExpectedRevisions
	target   pythonruntime.CanonicalTarget
	source   *pythonruntime.CanonicalTarget
	parents  map[string]DocumentRevision
}

// Begin returns m with the revision it must expect, and its landing. A folder's
// expected time moves only when it was still the expected one immediately
// before this step.
func (e *ExpectedRevisions) Begin(ctx context.Context, m StagedFileMutation) (StagedFileMutation, *Landing) {
	m.BaseRevision = e.base(m.Target, m.BaseRevision)
	parents := make(map[string]DocumentRevision)
	if m.Operation != opSetTimes {
		for _, target := range []*pythonruntime.CanonicalTarget{&m.Target, m.Source} {
			if target == nil {
				continue
			}
			key := e.key(parentTarget(*target))
			parent, ok := e.directories[key]
			if !ok {
				continue
			}
			want := e.base(parent.Target, parent.BaseRevision)
			if mtime, ok := e.directoryTime(ctx, parent.Target, want); ok && mtime == want.ModTimeUnixNano {
				parents[key] = want
			}
		}
	}
	return m, &Landing{expected: e, target: m.Target, source: m.Source, parents: parents}
}

// Folders returns the folders whose time the step has just moved. Call it
// immediately after an effect, so a later change by anyone else still shows.
func (l *Landing) Folders(ctx context.Context) map[string]DocumentRevision {
	moved := make(map[string]DocumentRevision, len(l.parents))
	for key, want := range l.parents {
		if mtime, ok := l.expected.directoryTime(ctx, l.expected.directories[key].Target, want); ok {
			want.ModTimeUnixNano = mtime
			moved[key] = want
		}
	}
	maps.Copy(l.expected.known, moved)
	maps.Copy(l.parents, moved)
	return moved
}

// Before returns the folders as they were expected before the effect.
func (l *Landing) Before() map[string]DocumentRevision { return l.parents }

// Unsettled returns the folders without a time. After a stop during the effect
// nobody can tell which time the effect gave them.
func (l *Landing) Unsettled() map[string]DocumentRevision {
	out := maps.Clone(l.parents)
	for key, folder := range out {
		folder.HasModTime, folder.ModTimeUnixNano = false, 0
		out[key] = folder
	}
	return out
}

// Entries returns the step's own target at the revision it committed. The entry
// that a whole move took away is absent: the program may make another there.
func (l *Landing) Entries(committed DocumentRevision, whole bool) map[string]DocumentRevision {
	entries := make(map[string]DocumentRevision, 2)
	if whole && l.source != nil {
		entries[l.expected.key(*l.source)] = absentDocumentRevision(*l.source)
	}
	entries[l.expected.key(l.target)] = committed
	maps.Copy(l.expected.known, entries)
	return entries
}

func (e *ExpectedRevisions) directoryTime(ctx context.Context, target pythonruntime.CanonicalTarget, want DocumentRevision) (int64, bool) {
	if !want.HasModTime || want.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := e.store.StatDocument(ctx, target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == want.BackingIdentity
}
