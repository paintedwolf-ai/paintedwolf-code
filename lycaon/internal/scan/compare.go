package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// CompareReject is a structured scan_compare validation failure, formatted for tools.
type CompareReject struct {
	Code policycode.Code
	Data map[string]any
}

func (e *CompareReject) Error() string {
	if e == nil {
		return ""
	}
	return e.Code.String()
}

func (e *CompareReject) RejectCode() policycode.Code {
	if e == nil {
		return policycode.Code{}
	}
	return e.Code
}

func (e *CompareReject) RejectData() map[string]any {
	if e == nil {
		return nil
	}
	return e.Data
}

// An omitted baseline selects the preceding compatible complete scan.
func ResolveCompareBaseline(ctx context.Context, coord ScanCoordinator, oldScanID, newScanID string, visible ScanVisible) (string, error) {
	if coord == nil {
		return "", fmt.Errorf("scan coordinator not configured")
	}
	oldScanID = strings.TrimSpace(oldScanID)
	newScanID = strings.TrimSpace(newScanID)
	if newScanID == "" {
		return "", fmt.Errorf("new_scan_id is required")
	}
	if oldScanID != "" {
		return oldScanID, nil
	}
	latest, err := coord.Get(ctx, newScanID)
	if err != nil {
		return "", err
	}
	if latest == nil {
		return "", &CompareReject{Code: policycode.ScanCompareNewNotFound}
	}
	baseline, err := coord.PreviousComplete(ctx, *latest, visible)
	if err != nil {
		return "", err
	}
	if baseline == nil || strings.TrimSpace(baseline.ID) == "" {
		return "", &CompareReject{
			Code: policycode.ScanCompareOldNotFound,
			Data: map[string]any{"reason": "no_previous_complete", "scan_baseline_missing": true},
		}
	}
	return baseline.ID, nil
}

// Compare returns finding-set differences between compatible complete scans.
func (c *CoordinatorImpl) Compare(ctx context.Context, oldScanID, newScanID string) (*Comparison, error) {
	if c == nil || c.reads == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	oldScanID = strings.TrimSpace(oldScanID)
	newScanID = strings.TrimSpace(newScanID)
	if oldScanID == "" || newScanID == "" {
		return nil, fmt.Errorf("old_scan_id and new_scan_id required")
	}
	if oldScanID == newScanID {
		return nil, &CompareReject{Code: policycode.ScanCompareSameScan}
	}

	metadata, err := c.findings.metadata(ctx, []string{oldScanID, newScanID})
	if err != nil {
		return nil, err
	}
	var oldScan, newScan *api.CodeScan
	for i := range metadata {
		if metadata[i].ID == oldScanID {
			oldScan = &metadata[i]
		}
		if metadata[i].ID == newScanID {
			newScan = &metadata[i]
		}
	}
	if oldScan == nil {
		return nil, &CompareReject{Code: policycode.ScanCompareOldNotFound}
	}
	if newScan == nil {
		return nil, &CompareReject{Code: policycode.ScanCompareNewNotFound}
	}
	if err := validateComparison(oldScan, newScan); err != nil {
		return nil, err
	}
	if err := c.validateBoundedComparison(ctx, oldScan, newScan); err != nil {
		return nil, err
	}
	if raw, err := c.reads.tx.queries.GetScanComparison(ctx, db.GetScanComparisonParams{OldSetID: oldScan.FindingSetID, NewSetID: newScan.FindingSetID}); err == nil {
		var cached Comparison
		err := json.Unmarshal([]byte(raw), &cached)
		return &cached, err
	} else if !db.IsNoRows(err) {
		return nil, err
	}
	var response *Comparison
	err = c.findings.tx.inTx(ctx, func(q *db.Queries, _ *sql.Tx) error {
		var err error
		response, err = comparisonProjection(ctx, q, oldScan, newScan)
		return err
	})
	return response, err
}

func validateComparison(oldScan, newScan *api.CodeScan) error {
	if oldScan.Status != api.CodeScanStatusComplete || newScan.Status != api.CodeScanStatusComplete {
		return &CompareReject{Code: policycode.ScanCompareNotComplete, Data: map[string]any{"scan_old_status": string(oldScan.Status), "scan_new_status": string(newScan.Status)}}
	}
	if oldScan.CanonicalPath != newScan.CanonicalPath {
		return &CompareReject{Code: policycode.ScanCompareProjectMismatch}
	}
	if oldScan.ScannerID != newScan.ScannerID {
		return &CompareReject{Code: policycode.ScanCompareScannerMismatch}
	}
	if oldScan.FingerprintScheme == "" || oldScan.FingerprintScheme != newScan.FingerprintScheme {
		return &CompareReject{Code: policycode.ScanCompareFingerprintSchemeMismatch}
	}
	if oldScan.ExecutionFingerprint == "" || oldScan.ExecutionFingerprint != newScan.ExecutionFingerprint {
		return &CompareReject{Code: policycode.ScanCompareDefinitionMismatch}
	}
	if !oldScan.CoverageStatus.IsEstablishesAbsence() || !newScan.CoverageStatus.IsEstablishesAbsence() {
		return &CompareReject{Code: policycode.ScanCompareCoverageIncomplete}
	}
	if oldScan.FindingSetID == "" || newScan.FindingSetID == "" {
		return &CompareReject{Code: policycode.ScanCompareCoverageIncomplete}
	}
	return nil
}

func comparisonProjection(ctx context.Context, q *db.Queries, oldScan, newScan *api.CodeScan) (*Comparison, error) {
	raw, err := q.GetScanComparison(ctx, db.GetScanComparisonParams{OldSetID: oldScan.FindingSetID, NewSetID: newScan.FindingSetID})
	if err == nil {
		var response Comparison
		if err := json.Unmarshal([]byte(raw), &response); err != nil {
			return nil, err
		}
		return &response, nil
	}
	if !db.IsNoRows(err) {
		return nil, err
	}
	load := func(id string) ([]api.SecurityFinding, error) {
		row, err := q.GetScanFindingSetForScan(ctx, id)
		if err != nil {
			return nil, err
		}
		return loadFindingEntries(ctx, q, row.ID)
	}
	oldFindings, err := load(oldScan.ID)
	if err != nil {
		return nil, err
	}
	newFindings, err := load(newScan.ID)
	if err != nil {
		return nil, err
	}
	response := BuildComparison(oldScan.ID, newScan.ID, oldFindings, newFindings)
	encoded, err := literaljson.Marshal(response)
	if err != nil {
		return nil, err
	}
	boardJSON, err := literaljson.Marshal(compactBoardComparison(response))
	if err != nil {
		return nil, err
	}
	err = q.PutScanComparison(ctx, db.PutScanComparisonParams{OldSetID: oldScan.FindingSetID, NewSetID: newScan.FindingSetID, ResponseJson: string(encoded), BoardJson: string(boardJSON)})
	return response, err
}

func compactBoardComparison(response *Comparison) *Comparison {
	compact := *response
	compact.NewFindings = nil
	compact.ResolvedFindings = nil
	compact.PersistedFindings = nil
	for _, stub := range BoardCompareStubsFromFindings(response.NewFindings, boardCompareTopNewCap) {
		compact.NewFindings = append(compact.NewFindings, api.SecurityFinding{
			RuleID: stub.RuleID, Locations: []api.SecurityFindingLocation{{URI: stub.File}},
		})
	}
	return &compact
}

// BuildComparison diffs oldFindings against newFindings and computes capped
// buckets, exact totals, severity splits, and truncation for those findings.
func BuildComparison(oldScanID, newScanID string, oldFindings, newFindings []api.SecurityFinding) *Comparison {
	newFull, resolvedFull, persistedFull := diffCompareFindings(oldFindings, newFindings)

	sort.SliceStable(newFull, func(i, j int) bool {
		return api.FindingLevelRank(newFull[i].Level) < api.FindingLevelRank(newFull[j].Level)
	})

	cap := scancfg.DefaultAgentBudget().MaxGuidanceFindings
	listTruncated := false
	newListed, listTruncated := capCompareBucket(newFull, cap, listTruncated)
	resolvedListed, listTruncated := capCompareBucket(resolvedFull, cap, listTruncated)
	persistedListed, listTruncated := capCompareBucket(persistedFull, cap, listTruncated)

	return &Comparison{
		OldScanID:         oldScanID,
		NewScanID:         newScanID,
		NewFindings:       newListed,
		ResolvedFindings:  resolvedListed,
		PersistedFindings: persistedListed,
		NewCount:          len(newFull),
		ResolvedCount:     len(resolvedFull),
		PersistedCount:    len(persistedFull),
		NewByLevel:        compareFindingsByLevel(newFull),
		ResolvedByLevel:   compareFindingsByLevel(resolvedFull),
		Truncated:         listTruncated,
	}
}

// CompareScoped compares oldScan and newScan within scope. When scope restricts
// or filters readable paths, both scans are narrowed through scope.ViewScan
// before diffing and capping so hidden findings never displace visible rows or
// trigger budget truncation. Otherwise it returns coord.Compare unchanged.
func CompareScoped(ctx context.Context, coord ScanCoordinator, oldScan, newScan api.CodeScan, scope *scanfindings.InventoryScope) (*Comparison, bool, error) {
	resp, err := coord.Compare(ctx, oldScan.ID, newScan.ID)
	if err != nil {
		return nil, false, err
	}
	if resp == nil || scope == nil || (scope.Readable == nil && !scope.Limited()) {
		return resp, false, nil
	}
	scopedOld, oldCounts := scope.ViewScan(oldScan)
	scopedNew, newCounts := scope.ViewScan(newScan)
	withheld := oldCounts.Withheld || newCounts.Withheld
	oldFindings := scopedOld.Findings
	if !oldCounts.Known {
		oldFindings = nil
	}
	newFindings := scopedNew.Findings
	if !newCounts.Known {
		newFindings = nil
	}
	return BuildComparison(oldScan.ID, newScan.ID, oldFindings, newFindings), withheld, nil
}

// PreviousComplete returns the prior comparable complete scan, within latest's
// delegation when it has one, or nil when none.
func (c *CoordinatorImpl) PreviousComplete(ctx context.Context, latest api.CodeScan, visible ScanVisible) (*api.CodeScan, error) {
	if c == nil || c.reads == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	return c.reads.PreviousComplete(ctx, latest, visible)
}

type compareMatchIndex struct {
	byPrimary  map[string]int
	byAdvisory map[string][]int
}

func buildCompareIndex(findings []api.SecurityFinding) compareMatchIndex {
	idx := compareMatchIndex{
		byPrimary:  make(map[string]int, len(findings)),
		byAdvisory: make(map[string][]int),
	}
	for i, f := range findings {
		if key := strings.TrimSpace(f.Fingerprints.Primary); key != "" {
			idx.byPrimary[key] = i
		}
		if osv := advisoryOSVID(f); osv != "" {
			idx.byAdvisory[osv] = append(idx.byAdvisory[osv], i)
		}
	}
	return idx
}

func diffCompareFindings(oldFindings, newFindings []api.SecurityFinding) (newBucket, resolvedBucket, persistedBucket []api.SecurityFinding) {
	idx := buildCompareIndex(oldFindings)
	matched := make([]bool, len(oldFindings))

	for _, f := range newFindings {
		if key := strings.TrimSpace(f.Fingerprints.Primary); key != "" {
			if oi, ok := idx.byPrimary[key]; ok && !matched[oi] {
				persistedBucket = append(persistedBucket, f)
				matched[oi] = true
				continue
			}
		}
		if osv := advisoryOSVID(f); osv != "" {
			if matchedAdvisory(idx.byAdvisory[osv], matched) {
				persistedBucket = append(persistedBucket, f)
				continue
			}
		}
		newBucket = append(newBucket, f)
	}

	for i, f := range oldFindings {
		if !matched[i] {
			resolvedBucket = append(resolvedBucket, f)
		}
	}
	return newBucket, resolvedBucket, persistedBucket
}

func matchedAdvisory(indices []int, matched []bool) bool {
	for _, oi := range indices {
		if !matched[oi] {
			matched[oi] = true
			return true
		}
	}
	return false
}

func advisoryOSVID(f api.SecurityFinding) string {
	if f.Properties == nil || f.Properties.Lycaon == nil || f.Properties.Lycaon.Advisory == nil {
		return ""
	}
	return strings.TrimSpace(f.Properties.Lycaon.Advisory.OSVID)
}

func compareFindingsByLevel(findings []api.SecurityFinding) map[string]int {
	out := map[string]int{}
	for _, key := range api.DefaultFindingLevelBucketKeys() {
		out[key] = 0
	}
	for _, f := range findings {
		level := string(f.Level)
		if level == "" {
			level = "unknown"
		}
		if _, ok := out[level]; !ok {
			level = "unknown"
		}
		out[level]++
	}
	return out
}

func capCompareBucket(in []api.SecurityFinding, cap int, truncated bool) ([]api.SecurityFinding, bool) {
	if cap <= 0 || len(in) <= cap {
		return in, truncated
	}
	return in[:cap], true
}

// Bounded comparisons require identical unobserved directories.
func (c *CoordinatorImpl) validateBoundedComparison(ctx context.Context, oldScan, newScan *api.CodeScan) error {
	if oldScan.CoverageStatus != api.ScanCoverageBounded && newScan.CoverageStatus != api.ScanCoverageBounded {
		return nil
	}
	before, err := c.unobservedBoundaries(ctx, oldScan.SourceSnapshotID)
	if err != nil {
		return err
	}
	after, err := c.unobservedBoundaries(ctx, newScan.SourceSnapshotID)
	if err != nil {
		return err
	}
	if !slices.Equal(before, after) {
		return &CompareReject{Code: policycode.ScanCompareCoverageIncomplete}
	}
	return nil
}

func (c *CoordinatorImpl) unobservedBoundaries(ctx context.Context, snapshotID string) ([]string, error) {
	rows, err := c.reads.tx.queries.ListSourceSnapshotBoundaries(ctx, snapshotID)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		if sandbox.BoundaryReason(row.Reason).Budgeted() {
			out = append(out, row.RootPath+"\x00"+row.Path)
		}
	}
	slices.Sort(out)
	return out, nil
}
