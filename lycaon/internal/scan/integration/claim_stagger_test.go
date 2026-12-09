package integration

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every bundled scanner's pending job is claimed, claim_last scanners after
// all others even when they were queued first.
func TestClaimNextHoldsClaimLastScannersBack(t *testing.T) {
	catalog, err := scancatalog.LoadScannerConfig()
	testutil.FailErr(t, "load scanner catalog", err)
	claimLast := catalog.ClaimLastScannerIDs()

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "claim.db"))
	store := scan.NewSQLStore(sqlDB)
	dir := t.TempDir()
	ctx := context.Background()
	var ordered []string
	for _, entry := range slices.Backward(catalog.Scanners) {
		testutil.FailErr(t, "insert "+entry.ID, store.Runs.Insert(ctx, api.CodeScan{
			ID: "scan-" + entry.ID, CanonicalPath: dir, Status: api.CodeScanStatusPending,
			ScannerID: entry.ID, Categories: entry.CategoriesAPI(),
		}, nil, ""))
		ordered = append(ordered, entry.ID)
	}
	var got []string
	for range ordered {
		claimed, err := store.Runs.ClaimNext(ctx)
		testutil.FailErr(t, "ClaimNext", err)
		got = append(got, claimed.ScannerID)
	}
	held := false
	for _, id := range got {
		if slices.Contains(claimLast, id) {
			held = true
		} else if held {
			t.Fatalf("claim order %v puts %q after a claim_last scanner (%v)", got, id, claimLast)
		}
	}
}
