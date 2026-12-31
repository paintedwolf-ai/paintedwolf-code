package scan

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// CompatibleBaseline reports whether candidate is a prior authoritative run
// whose scanner execution and finding identity are comparable with latest.
func CompatibleBaseline(candidate, latest api.CodeScan) bool {
	if candidate.WorkerSource != nil || latest.WorkerSource != nil || candidate.ID == "" || candidate.ID == latest.ID || candidate.Status != api.CodeScanStatusComplete {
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

// ScanVisible reports whether the caller may see candidate as a comparison
// baseline. Returning an error ends the search with that error.
type ScanVisible func(ctx context.Context, candidate api.CodeScan) (bool, error)

// PreviousComplete returns the prior authoritative run whose scanner execution
// and finding identity are comparable with latest. When visible is non-nil, it
// is called only for candidates that are otherwise compatible, and any error
// ends the search.
func (s *ReadStore) PreviousComplete(ctx context.Context, latest api.CodeScan, visible ScanVisible) (*api.CodeScan, error) {
	if s == nil || latest.ID == "" {
		return nil, nil
	}
	var scans []api.CodeScan
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		rows, err := qtx.ListScansByCanonicalPath(ctx, latest.CanonicalPath)
		if err != nil {
			return err
		}
		scans = codeScansFromRows(rows)
		for index := range scans {
			if err := hydrateScanFacts(ctx, qtx, &scans[index]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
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
		if visible != nil {
			ok, err := visible(ctx, *candidate)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
		}
		return s.Get(ctx, candidate.ID)
	}
	return nil, nil
}
