package scan

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// PreviousComplete returns the prior authoritative run whose scanner execution
// and finding identity are comparable with latest.
func (s *ReadStore) PreviousComplete(ctx context.Context, latest api.CodeScan) (*api.CodeScan, error) {
	if s == nil {
		return nil, nil
	}
	if latest.ID == "" {
		return nil, nil
	}
	rows, err := s.tx.queries.ListScansByCanonicalPath(ctx, latest.CanonicalPath)
	if err != nil {
		return nil, err
	}
	seenLatest := false
	for _, row := range rows {
		candidate, err := scanStateFromRow(row)
		if err != nil {
			return nil, err
		}
		if !seenLatest {
			seenLatest = candidate.ID == latest.ID
			continue
		}
		if candidate.Status != api.CodeScanStatusComplete || !SameCategories(candidate.Categories, latest.Categories) {
			continue
		}
		if delegationID := strings.TrimSpace(latest.DelegationID); delegationID != "" {
			if candidate.DelegationID != delegationID {
				continue
			}
		} else if candidate.CanonicalPath != latest.CanonicalPath {
			continue
		}
		if err := hydrateScanFacts(ctx, s.tx.db, candidate); err != nil {
			return nil, err
		}
		if candidate.ScannerID != latest.ScannerID ||
			candidate.ExecutionFingerprint != latest.ExecutionFingerprint ||
			candidate.FingerprintScheme != latest.FingerprintScheme ||
			!candidate.CoverageStatus.IsEstablishesAbsence() || candidate.FindingSetID == "" {
			continue
		}
		return s.scanFromRow(ctx, row)
	}
	return nil, nil
}
