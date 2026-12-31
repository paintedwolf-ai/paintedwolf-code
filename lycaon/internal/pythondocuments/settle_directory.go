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
	revision    func(*planEntry) DocumentRevision
	directories map[*planEntry]*survivingMutation
}

// pendingParent is a folder whose times are still to be set, and its path now.
type pendingParent struct {
	times  *survivingMutation
	target pythonruntime.CanonicalTarget
}

func trackDirectoryTimes(store DocumentStore, revision func(*planEntry) DocumentRevision, mutations []survivingMutation) *pendingDirectoryTimes {
	directories := make(map[*planEntry]*survivingMutation)
	for i := range mutations {
		if mutations[i].directoryTimes() {
			directories[mutations[i].entry] = &mutations[i]
		}
	}
	return &pendingDirectoryTimes{store: store, revision: revision, directories: directories}
}

func (d *pendingDirectoryTimes) childCommitted(ctx context.Context, parents []pendingParent) {
	for _, parent := range parents {
		if mt, ok := d.directoryTime(ctx, parent); ok {
			parent.times.afterChild = &mt
		}
	}
}

// Only a successful direct child edit may advance the expected directory
// mtime. Check the existing expectation before publication and keep the pin.
func (d *pendingDirectoryTimes) pendingParents(ctx context.Context, m survivingMutation) []pendingParent {
	var parents []pendingParent
	for _, folder := range m.parents {
		times := d.directories[folder.entry]
		if times == nil {
			continue
		}
		want := d.revision(folder.entry).ModTimeUnixNano
		if times.afterChild != nil {
			want = *times.afterChild
		}
		parent := pendingParent{times, folder.target}
		if mt, ok := d.directoryTime(ctx, parent); ok && mt == want {
			parents = append(parents, parent)
		}
	}
	return parents
}

func (d *pendingDirectoryTimes) directoryTime(ctx context.Context, parent pendingParent) (int64, bool) {
	base := d.revision(parent.times.entry)
	if !base.HasModTime || base.BackingIdentity == "" {
		return 0, false
	}
	snap, errno := d.store.StatDocument(ctx, parent.target)
	return snap.Revision.ModTimeUnixNano, errno == pythonruntime.ErrnoSuccess && snap.IsDir &&
		snap.Revision.HasModTime && snap.Revision.BackingIdentity == base.BackingIdentity
}
