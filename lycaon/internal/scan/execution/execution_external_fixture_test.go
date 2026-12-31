package execution_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
)

// newTestCoordinator uses published source snapshots.
func newTestCoordinator(t *testing.T, store *scan.SQLStore, head scan.HeadSHAReader) *scan.CoordinatorImpl {
	t.Helper()
	return scan.NewCoordinator(store, head, snapshottest.Open(t, store.DB(), t.TempDir()))
}
