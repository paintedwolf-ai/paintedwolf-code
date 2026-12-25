package scan

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// AbsentFinding is a finding the ledger holds as no longer reported.
type AbsentFinding struct {
	Finding api.SecurityFinding
	// Proven reports whether the scan that stopped reporting it proved it gone.
	Proven bool

	lastScan  string
	execution string
}

// Unsettled reports whether a scan's proof would tell the ledger something new:
// the absence was never proven, or it was under another execution identity.
func (f AbsentFinding) Unsettled(scan *api.CodeScan) bool {
	return scan.ExecutionFingerprint != "" && f.lastScan != scan.ID &&
		(!f.Proven || f.execution != scan.ExecutionFingerprint)
}

// AbsentFindings returns what a scanner series once reported and no longer
// does, keyed by finding identity.
func (s *FindingStore) AbsentFindings(ctx context.Context, canonicalPath, scannerID string) (map[string]AbsentFinding, error) {
	findings := make(map[string]AbsentFinding)
	for offset := int64(0); ; offset += MaxLedgerPageSize {
		rows, err := s.tx.queries.ListAbsentScanFindings(ctx, db.ListAbsentScanFindingsParams{
			CanonicalPath: canonicalPath, ScannerID: scannerID, PageLimit: MaxLedgerPageSize, PageOffset: offset,
		})
		if err != nil {
			return nil, fmt.Errorf("read absent findings: %w", err)
		}
		for _, row := range rows {
			absent := AbsentFinding{
				Proven:    coverageProvesAbsence(api.ScanTargetKind(row.LeftTargetKind), api.ScanCoverageStatus(row.LeftCoverage)),
				lastScan:  row.LastScanID,
				execution: row.LeftExecution,
			}
			if err := json.Unmarshal([]byte(row.FindingJson), &absent.Finding); err != nil {
				return nil, fmt.Errorf("decode absent finding %s: %w", row.Fingerprint, err)
			}
			findings[row.Fingerprint] = absent
		}
		if len(rows) < MaxLedgerPageSize {
			return findings, nil
		}
	}
}
