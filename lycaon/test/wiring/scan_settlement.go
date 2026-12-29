package wiring

import (
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// FoundIn reports one finding named for the scanned folder.
func FoundIn(dir string) []wire.SecurityFinding {
	return []wire.SecurityFinding{findingstest.Finding("in "+dir, wire.FindingLevelHigh, "finding", "tracked.txt", 1)}
}

// SettleNextScan ends the next pending scan as the scan runner does: with what
// found reports for the scanned folder, or with a failure when found is nil.
// The scan must belong to assessment, unless that is empty.
func (h *Harness) SettleNextScan(t *testing.T, assessment string, found func(dir string) []wire.SecurityFinding) *wire.CodeScan {
	t.Helper()
	store := scan.NewSQLStore(h.DB)
	claimed, err := store.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	if assessment != "" && claimed.AssessmentID != assessment {
		t.Fatalf("claimed a scan of %q, want %q", claimed.AssessmentID, assessment)
	}
	var won bool
	if found == nil {
		won, err = store.Runs.FinalizeFailure(t.Context(), claimed, wire.CodeScanStatusFailed, "SCAN_FAILED", "scanner stopped")
	} else {
		findings := found(claimed.CanonicalPath)
		won, err = store.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: len(findings), Findings: findings})
	}
	testutil.FailErr(t, "settle scan", err)
	if !won {
		t.Fatal("another worker settled the scan")
	}
	settled, err := store.Reads.Get(t.Context(), claimed.ID)
	testutil.FailErr(t, "load settled scan", err)
	h.Server.Admin.Scan.Cadence.OnTerminal(t.Context(), *settled)
	return settled
}
