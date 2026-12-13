package integration

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/scan"
	scanbase "github.com/lycaon/lycaon/internal/scan/base"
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

// A pending scan with NULL scanner_id belongs to the ordinary group: ClaimNext
// claims it ahead of an older claim_last scan while still skipping warming rows.
func TestClaimNextClaimsNullScannerBeforeOlderClaimLast(t *testing.T) {
	catalog, err := scancatalog.LoadScannerConfig()
	testutil.FailErr(t, "load scanner catalog", err)
	claimLast := catalog.ClaimLastScannerIDs()
	if len(claimLast) == 0 {
		t.Fatal("expected at least one claim_last scanner in bundled catalog")
	}

	sqlDB := testdbfixture.OpenPath(t, filepath.Join(t.TempDir(), "claim-null.db"))
	store := scan.NewSQLStore(sqlDB)
	dir := t.TempDir()
	ctx := context.Background()
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	testutil.FailErr(t, "insert warming scan", store.Runs.Insert(ctx, api.CodeScan{
		ID: "scan-warming", CanonicalPath: dir, Status: api.CodeScanStatusPending,
		SourceSnapshotID: api.SourceSnapshotWarming, CreatedAt: base,
	}, nil, ""))
	testutil.FailErr(t, "insert older claim_last scan", store.Runs.Insert(ctx, api.CodeScan{
		ID: "scan-claim-last", CanonicalPath: dir, Status: api.CodeScanStatusPending,
		ScannerID: claimLast[0], CreatedAt: base.Add(time.Second),
	}, nil, ""))
	testutil.FailErr(t, "insert newer null-scanner scan", store.Runs.Insert(ctx, api.CodeScan{
		ID: "scan-null-scanner", CanonicalPath: dir, Status: api.CodeScanStatusPending,
		ScannerID: "", CreatedAt: base.Add(2 * time.Second),
	}, nil, ""))

	first, err := store.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext first", err)
	if first.ID != "scan-null-scanner" {
		t.Fatalf("first claimed = %q, want scan-null-scanner ahead of older claim_last", first.ID)
	}

	second, err := store.Runs.ClaimNext(ctx)
	testutil.FailErr(t, "ClaimNext second", err)
	if second.ID != "scan-claim-last" {
		t.Fatalf("second claimed = %q, want scan-claim-last", second.ID)
	}

	if third, err := store.Runs.ClaimNext(ctx); !errors.Is(err, scanbase.ErrNoPendingScans) {
		t.Fatalf("third ClaimNext = (%v, %v), want ErrNoPendingScans while only warming remains", third, err)
	}
}
