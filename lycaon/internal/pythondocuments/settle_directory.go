package pythondocuments

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (m survivingMutation) directoryTimes() bool {
	return m.isDir && m.op == "set_times"
}

// Only a successful direct child edit may advance the expected directory
// mtime. Check the existing expectation before publication and keep the pin.
func (a *OverlayAdapter) pendingParents(ctx context.Context, directories map[CanonicalKey]*survivingMutation, m survivingMutation) []*survivingMutation {
	if len(directories) == 0 || m.op == "set_times" {
		return nil
	}
	var parents []*survivingMutation
	for _, target := range []*pythonruntime.CanonicalTarget{&m.target, m.source} {
		if target == nil {
			continue
		}
		parent := directories[a.canonicalKey(parentTarget(*target))]
		if parent == nil || (len(parents) > 0 && parent == parents[0]) {
			continue
		}
		want := a.pinnedBase(parent.target).ModTimeUnixNano
		if parent.afterChild != nil {
			want = *parent.afterChild
		}
		if mt, ok := a.directoryTime(ctx, parent); ok && mt == want {
			parents = append(parents, parent)
		}
	}
	return parents
}

func (a *OverlayAdapter) directoryTime(ctx context.Context, parent *survivingMutation) (int64, bool) {
	base := a.pinnedBase(parent.target)
	if !base.HasModTime || base.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := a.store.StatDocument(ctx, parent.target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == base.BackingIdentity
}
