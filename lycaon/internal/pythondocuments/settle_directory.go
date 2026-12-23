package pythondocuments

import (
	"context"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (m survivingMutation) directoryTimes() bool {
	return m.isDir && m.op == "set_times"
}

type pendingDirectoryTimes struct {
	store       DocumentStore
	pins        *RevisionPinTable
	directories map[CanonicalKey]*survivingMutation
}

func trackDirectoryTimes(store DocumentStore, pins *RevisionPinTable, mutations []survivingMutation) *pendingDirectoryTimes {
	directories := make(map[CanonicalKey]*survivingMutation)
	for i := range mutations {
		if mutations[i].directoryTimes() {
			directories[mutations[i].key] = &mutations[i]
		}
	}
	return &pendingDirectoryTimes{store: store, pins: pins, directories: directories}
}

func (d *pendingDirectoryTimes) childCommitted(ctx context.Context, parents []*survivingMutation) {
	for _, parent := range parents {
		if mt, ok := d.directoryTime(ctx, parent); ok {
			parent.afterChild = &mt
		}
	}
}

// Only a successful direct child edit may advance the expected directory
// mtime. Check the existing expectation before publication and keep the pin.
func (d *pendingDirectoryTimes) pendingParents(ctx context.Context, m survivingMutation) []*survivingMutation {
	if len(d.directories) == 0 || m.op == "set_times" {
		return nil
	}
	var parents []*survivingMutation
	for _, target := range []*pythonruntime.CanonicalTarget{&m.target, m.source} {
		if target == nil {
			continue
		}
		parent := d.directories[d.pins.keyOf(parentTarget(*target))]
		if parent == nil || (len(parents) > 0 && parent == parents[0]) {
			continue
		}
		want := d.pins.pinnedBase(parent.target).ModTimeUnixNano
		if parent.afterChild != nil {
			want = *parent.afterChild
		}
		if mt, ok := d.directoryTime(ctx, parent); ok && mt == want {
			parents = append(parents, parent)
		}
	}
	return parents
}

func (d *pendingDirectoryTimes) directoryTime(ctx context.Context, parent *survivingMutation) (int64, bool) {
	base := d.pins.pinnedBase(parent.target)
	if !base.HasModTime || base.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := d.store.StatDocument(ctx, parent.target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == base.BackingIdentity
}
