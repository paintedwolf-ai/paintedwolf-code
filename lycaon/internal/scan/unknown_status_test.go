package scan

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnknownScanCoverageAndStatusFailClosed(t *testing.T) {
	t.Parallel()

	if got := coverageRank(api.ScanCoverageStatus("future_unknown")); got != -1 {
		t.Fatalf("coverageRank(future_unknown) = %d, want -1", got)
	}

	err := projectFixed(
		t.Context(),
		nil,
		&api.CodeScan{ID: "scan-1", CoverageStatus: api.ScanCoverageStatus("future_unknown")},
		api.SecurityFinding{Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-1"}},
		"2026-01-01T00:00:00Z",
	)
	if err == nil || !strings.Contains(err.Error(), "unknown coverage status") {
		t.Fatalf("projectFixed(future_unknown) = %v, want unknown coverage status error", err)
	}

	ledger := stubWorkflowScanLedger{
		scans: []api.CodeScan{{
			ID:        "scan-unknown",
			ScannerID: "lycaon-sast",
			Status:    api.CodeScanStatus("future_status"),
		}},
	}
	ob := &WorkflowObligation{Reads: ledger, Passes: ledger}
	res, err := ob.fullStatus(t.Context(), "run-1", "", obligationGateComplete)
	if err != nil {
		t.Fatalf("fullStatus error = %v", err)
	}
	if res.Status != api.ObligationStatusFailed || !strings.Contains(res.Error, "unknown code scan status") {
		t.Fatalf("fullStatus = %+v, want failed with unknown code scan status", res)
	}
}
