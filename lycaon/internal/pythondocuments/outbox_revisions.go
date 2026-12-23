package pythondocuments

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// ExpectedRevisions follows what one settlement's own steps change, so a later
// step on the same target, or on the folder that holds it, expects that change
// and still refuses anyone else's. Known is saved with the settlement receipt.
type ExpectedRevisions struct {
	Known map[string]DocumentRevision

	store       DocumentStore
	overlay     *OverlayAdapter
	directories map[string]StagedFileMutation
}

// ExpectRevisions prepares the steps in mutations, continuing from known.
func ExpectRevisions(store DocumentStore, overlay *OverlayAdapter, mutations []StagedFileMutation, known map[string]DocumentRevision) *ExpectedRevisions {
	if known == nil {
		known = make(map[string]DocumentRevision)
	}
	e := &ExpectedRevisions{Known: known, store: store, overlay: overlay, directories: make(map[string]StagedFileMutation)}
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
	if known, ok := e.Known[e.key(target)]; ok {
		return known
	}
	return pinned
}

// Begin returns m with the revision it must expect, and the function that
// records its committed revision. A folder's expected time moves only when it
// was still the expected one immediately before this step.
func (e *ExpectedRevisions) Begin(ctx context.Context, m StagedFileMutation) (StagedFileMutation, func(committed DocumentRevision)) {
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
	return m, func(committed DocumentRevision) {
		e.Known[e.key(m.Target)] = committed
		for key, want := range parents {
			if mtime, ok := e.directoryTime(ctx, e.directories[key].Target, want); ok {
				want.ModTimeUnixNano = mtime
				e.Known[key] = want
			}
		}
	}
}

func (e *ExpectedRevisions) directoryTime(ctx context.Context, target pythonruntime.CanonicalTarget, want DocumentRevision) (int64, bool) {
	if !want.HasModTime || want.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := e.store.StatDocument(ctx, target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == want.BackingIdentity
}
