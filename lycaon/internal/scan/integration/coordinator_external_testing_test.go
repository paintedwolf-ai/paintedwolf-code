package integration

import (
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/snapshottest"
	"github.com/lycaon/lycaon/pkg/api"
)

// newTestCoordinator uses published source snapshots.
func newTestCoordinator(t *testing.T, store *scan.SQLStore, head scan.HeadSHAReader) *scan.CoordinatorImpl {
	t.Helper()
	return scan.NewCoordinator(store, head, snapshottest.Open(t, store.DB(), t.TempDir()))
}

func claimScan(t *testing.T, store *scan.SQLStore, id string) *api.CodeScan {
	t.Helper()
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	if claimed.ID != id {
		t.Fatalf("claimed scan %q want %q", claimed.ID, id)
	}
	return claimed
}
