package scan

import (
	"testing"

	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
)

// newTestCoordinator binds scans to published source snapshots.
func newTestCoordinator(t *testing.T, store *SQLStore, head HeadSHAReader) *CoordinatorImpl {
	t.Helper()
	return NewCoordinator(store, head, snapshottest.Open(t, store.DB(), t.TempDir()))
}

// publishTestSnapshot returns the manifest ID used to resolve scan input.
func publishTestSnapshot(t *testing.T, snapshots *sourcesnapshot.Store, projectDir string) string {
	t.Helper()
	snapshot, err := snapshots.EnsurePath(t.Context(), projectDir, sourcesnapshot.VerifyStat)
	testutil.FailErr(t, "publish source snapshot", err)
	return snapshot.ID
}
