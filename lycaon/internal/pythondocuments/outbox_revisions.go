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
			e.directories[e.targetKey(m)] = m
		}
	}
	return e
}

func canonicalKeyString(k CanonicalKey) string {
	return CanonicalTargetKey(pythonruntime.CanonicalTarget{Namespace: k.Namespace, RootID: k.RootID, Branch: k.Branch, RelPath: k.RelPath})
}

// key folds names the way the workspace root does.
func (e *ExpectedRevisions) key(target pythonruntime.CanonicalTarget) string {
	k := CanonicalKeyOf(target)
	if e.overlay != nil {
		k = e.overlay.pins.keyOf(target)
	}
	return canonicalKeyString(k)
}

func (e *ExpectedRevisions) targetKey(m StagedFileMutation) string {
	if m.TargetKey != "" {
		return m.TargetKey
	}
	return e.key(m.Target)
}

func (e *ExpectedRevisions) parentKey(m StagedFileMutation) string {
	if m.ParentKey != "" {
		return m.ParentKey
	}
	return e.key(parentTarget(m.Target))
}

func (e *ExpectedRevisions) sourceKey(m StagedFileMutation) string {
	if m.SourceKey != "" {
		return m.SourceKey
	}
	return e.key(*m.Source)
}

func (e *ExpectedRevisions) sourceParentKey(m StagedFileMutation) string {
	if m.SourceParentKey != "" {
		return m.SourceParentKey
	}
	return e.key(parentTarget(*m.Source))
}

func (e *ExpectedRevisions) base(key string, pinned DocumentRevision) DocumentRevision {
	if known, ok := e.known[key]; ok {
		return known
	}
	return pinned
}

// Landing is one step's effect on what later steps must expect.
type Landing struct {
	expected  *ExpectedRevisions
	target    pythonruntime.CanonicalTarget
	targetKey string
	source    *pythonruntime.CanonicalTarget
	sourceKey string
	parents   map[string]DocumentRevision
}

// Begin returns m with the revision it must expect, and its landing. A folder's
// expected time moves only when it was still the expected one immediately
// before this step.
func (e *ExpectedRevisions) Begin(ctx context.Context, m StagedFileMutation) (StagedFileMutation, *Landing) {
	tKey := e.targetKey(m)
	m.BaseRevision = e.base(tKey, m.BaseRevision)
	var sKey string
	if m.Source != nil {
		sKey = e.sourceKey(m)
		if known, ok := e.known[sKey]; ok {
			srcRev := known
			m.SourceBaseRevision = &srcRev
		}
	}
	parents := make(map[string]DocumentRevision)
	if m.Operation != opSetTimes {
		parentKeys := []string{e.parentKey(m)}
		if m.Source != nil {
			parentKeys = append(parentKeys, e.sourceParentKey(m))
		}
		for _, key := range parentKeys {
			parent, ok := e.directories[key]
			if !ok {
				continue
			}
			want := e.base(key, parent.BaseRevision)
			if mtime, ok := e.directoryTime(ctx, parent.Target, want); ok && mtime == want.ModTimeUnixNano {
				parents[key] = want
			}
		}
	}
	return m, &Landing{expected: e, target: m.Target, targetKey: tKey, source: m.Source, sourceKey: sKey, parents: parents}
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
		entries[l.sourceKey] = absentDocumentRevision(*l.source)
	}
	entries[l.targetKey] = committed
	maps.Copy(l.expected.known, entries)
	return entries
}

func (e *ExpectedRevisions) directoryTime(ctx context.Context, target pythonruntime.CanonicalTarget, want DocumentRevision) (int64, bool) {
	if !want.HasModTime || want.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := e.store.StatDocument(withPathUse(ctx, PathReplace), target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == want.BackingIdentity
}
