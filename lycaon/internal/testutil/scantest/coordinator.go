// Package scantest builds coordinators backed by source publications.
package scantest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
)

// Coordinator builds a coordinator whose scans are pinned to real publications.
func Coordinator(t *testing.T, store *scan.SQLStore, head scan.HeadSHAReader) *scan.CoordinatorImpl {
	t.Helper()
	return scan.NewCoordinator(store, head, snapshottest.Open(t, store.DB(), t.TempDir()))
}
