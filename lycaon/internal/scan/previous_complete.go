package scan

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// CompatibleBaseline reports whether candidate is a prior authoritative run
// whose scanner execution and finding identity are comparable with latest.
func CompatibleBaseline(candidate, latest api.CodeScan) bool {
	if candidate.ID == "" || candidate.ID == latest.ID || candidate.Status != api.CodeScanStatusComplete {
		return false
	}
	if !SameCategories(candidate.Categories, latest.Categories) {
		return false
	}
	if delegationID := strings.TrimSpace(latest.DelegationID); delegationID != "" {
		if candidate.DelegationID != delegationID {
			return false
		}
	} else if candidate.CanonicalPath != latest.CanonicalPath {
		return false
	}
	return candidate.ScannerID == latest.ScannerID &&
		candidate.ExecutionFingerprint == latest.ExecutionFingerprint &&
		candidate.FingerprintScheme == latest.FingerprintScheme &&
		candidate.CoverageStatus.IsEstablishesAbsence() &&
		candidate.FindingSetID != ""
}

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
	scans := codeScansFromRows(rows)
	for index := range scans {
		if err := hydrateScanFacts(ctx, s.tx.db, &scans[index]); err != nil {
			return nil, err
		}
	}
	seenLatest := false
	for index := range scans {
		candidate := &scans[index]
		if !seenLatest {
			seenLatest = candidate.ID == latest.ID
			continue
		}
		if !CompatibleBaseline(*candidate, latest) {
			continue
		}
		return s.hydrateScan(ctx, candidate)
	}
	return nil, nil
}
