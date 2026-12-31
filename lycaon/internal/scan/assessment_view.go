package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// AssessmentView distinguishes the newest attempt from the newest complete,
// fully covered assessment that remains usable as security authority.
type AssessmentView struct {
	CurrentID       string
	Current         []api.CodeScan
	PreviousID      string
	Previous        []api.CodeScan
	LatestAttemptID string
	LatestAttempt   []api.CodeScan
	CurrentSummary  *api.BoardScanSummary
	LatestSummary   *api.BoardScanSummary
}

type assessmentRow struct {
	id       string
	required []string
}

// AssessmentView returns assessment aggregates newest first across paths
// from one read snapshot.
func (s *FindingStore) AssessmentView(ctx context.Context, canonicalPaths []string) (AssessmentView, error) {
	paths := uniqueNonEmpty(canonicalPaths)
	if len(paths) == 0 {
		return AssessmentView{}, nil
	}
	allowedJSON, err := literaljson.Marshal(paths)
	if err != nil {
		return AssessmentView{}, err
	}
	var view AssessmentView
	err = s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		var rows []db.BoardAssessmentCandidatesRow
		seenAssessments := make(map[string]struct{})
		for _, path := range paths {
			part, err := qtx.BoardAssessmentCandidates(ctx, db.BoardAssessmentCandidatesParams{
				CanonicalPath:    path,
				AllowedPathsJson: string(allowedJSON),
			})
			if err != nil {
				return err
			}
			for _, candidate := range part {
				if _, seen := seenAssessments[candidate.ID]; seen {
					continue
				}
				seenAssessments[candidate.ID] = struct{}{}
				rows = append(rows, candidate)
			}
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].CreatedAt == rows[j].CreatedAt {
				return rows[i].AdmissionOrder > rows[j].AdmissionOrder
			}
			return rows[i].CreatedAt > rows[j].CreatedAt
		})
		assessments := make([]assessmentRow, 0, len(rows))
		assessmentIDs := make([]string, 0, len(rows))
		for _, stored := range rows {
			row := assessmentRow{id: stored.ID}
			if err := json.Unmarshal([]byte(stored.RequiredScannersJson), &row.required); err != nil {
				return err
			}
			assessments = append(assessments, row)
			assessmentIDs = append(assessmentIDs, row.id)
		}
		if len(assessmentIDs) == 0 {
			return nil
		}
		bindings, err := qtx.ListAssessmentScanBindings(ctx, assessmentIDs)
		if err != nil {
			return err
		}
		scanIDs := make([]string, 0, len(bindings))
		seenScanIDs := make(map[string]struct{}, len(bindings))
		for _, binding := range bindings {
			if _, seen := seenScanIDs[binding.ScanID]; seen {
				continue
			}
			seenScanIDs[binding.ScanID] = struct{}{}
			scanIDs = append(scanIDs, binding.ScanID)
		}
		allScans, err := metadataWith(ctx, qtx, scanIDs)
		if err != nil {
			return err
		}
		scansByID := make(map[string]api.CodeScan, len(allScans))
		for index := range allScans {
			scansByID[allScans[index].ID] = allScans[index]
		}
		byAssessment := make(map[string][]api.CodeScan, len(assessments))
		for _, binding := range bindings {
			scan, ok := scansByID[binding.ScanID]
			if !ok {
				continue
			}
			scan.AssessmentID = binding.AssessmentID
			byAssessment[binding.AssessmentID] = append(byAssessment[binding.AssessmentID], scan)
		}
		var currentPass, latestPass *FullPass
		for _, assessment := range assessments {
			members := byAssessment[assessment.id]
			complete, pass, err := assessmentEstablishesAuthority(ctx, qtx, s.tx.series, assessment.id, assessment.required, members)
			if errors.Is(err, ErrCorruptPassRoots) {
				continue
			}
			if err != nil {
				return err
			}
			if view.LatestAttemptID == "" {
				view.LatestAttemptID = assessment.id
				view.LatestAttempt = append([]api.CodeScan(nil), members...)
				latestPass = pass
			}
			if view.CurrentID == "" && complete {
				view.CurrentID = assessment.id
				view.Current = append([]api.CodeScan(nil), members...)
				currentPass = pass
			} else if view.CurrentID != "" && view.PreviousID == "" && complete {
				view.PreviousID = assessment.id
				view.Previous = append([]api.CodeScan(nil), members...)
			}
			if view.CurrentID != "" && view.PreviousID != "" && view.LatestAttemptID != "" {
				break
			}
		}
		if view.CurrentSummary, err = assessmentSummaryWith(ctx, qtx, view.CurrentID, view.Current, currentPass); err != nil {
			return err
		}
		if view.LatestSummary, err = assessmentSummaryWith(ctx, qtx, view.LatestAttemptID, view.LatestAttempt, latestPass); err != nil {
			return err
		}
		return nil
	})
	return view, err
}

// assessmentEstablishesAuthority answers whether an assessment is complete:
// full-pass assessments delegate to FullPass.EstablishesAuthority, and delta
// assessments check their required scanners directly.
func assessmentEstablishesAuthority(ctx context.Context, q *db.Queries, series *SeriesStore, assessmentID string, required []string, scans []api.CodeScan) (bool, *FullPass, error) {
	pass, err := readFullPassByIDWith(ctx, q, series, assessmentID)
	if err != nil {
		return false, nil, err
	}
	if pass != nil {
		return pass.EstablishesAuthority(), pass, nil
	}
	return deltaAssessmentComplete(required, scans), nil, nil
}

func deltaAssessmentComplete(required []string, scans []api.CodeScan) bool {
	if len(required) == 0 || len(scans) == 0 {
		return false
	}
	complete := make(map[string]bool, len(scans))
	for _, scan := range scans {
		if EstablishesAuthority(scan) {
			complete[scan.ScannerID] = true
		}
	}
	for _, scannerID := range required {
		if !complete[scannerID] {
			return false
		}
	}
	return true
}

// BuildAssessmentSummary aggregates member facts without reinterpreting their
// typed run or coverage outcomes.
func BuildAssessmentSummary(assessmentID string, scans []api.CodeScan) *api.BoardScanSummary {
	if strings.TrimSpace(assessmentID) == "" {
		return nil
	}
	return buildScanSummary(assessmentID, scans)
}

func buildScanSummary(assessmentID string, scans []api.CodeScan) *api.BoardScanSummary {
	if len(scans) == 0 {
		return nil
	}
	out := &api.BoardScanSummary{
		AssessmentID: assessmentID, ScannerCount: len(scans),
		Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete,
	}
	categorySet := map[api.ScanCategory]struct{}{}
	var findings []api.SecurityFinding
	var warnings []api.ScanWarning
	statuses := make(map[api.CodeScanStatus]bool)
	coverageMissing := false
	for index := range scans {
		scan := &scans[index]
		if index == 0 || scan.CreatedAt.After(out.CreatedAt) {
			out.CreatedAt = scan.CreatedAt
			out.Trigger = scan.Trigger
			out.SourceSnapshotID = scan.SourceSnapshotID
			out.HeadShort = ShortHeadSHA(scan.HeadSHA)
		}
		if scan.CompletedAt != nil && (out.CompletedAt == nil || scan.CompletedAt.After(*out.CompletedAt)) {
			completed := *scan.CompletedAt
			out.CompletedAt = &completed
		}
		if scan.StartedAt != nil && (out.StartedAt == nil || scan.StartedAt.Before(*out.StartedAt)) {
			started := *scan.StartedAt
			out.StartedAt = &started
		}
		out.LongRunning = out.LongRunning || scan.LongRunning
		if len(scan.Findings) > 0 {
			out.FindingsCount += len(scan.Findings)
		} else {
			out.FindingsCount += scan.FindingsCount
		}
		warnings = append(warnings, scan.Warnings...)
		findings = append(findings, scan.Findings...)
		for _, category := range scan.Categories {
			categorySet[category] = struct{}{}
		}
		statuses[scan.Status] = true
		if out.Error == "" {
			out.Error = strings.TrimSpace(scan.Error)
		}
		if scan.CoverageStatus == "" {
			coverageMissing = true
		} else if scan.CoverageStatus == api.ScanCoverageUnavailable {
			out.CoverageStatus = api.ScanCoverageUnavailable
		} else if coverageRank(scan.CoverageStatus) < coverageRank(out.CoverageStatus) {
			out.CoverageStatus = scan.CoverageStatus
		}
	}
	out.Status = aggregateAssessmentStatus(statuses)
	if coverageMissing {
		out.CoverageStatus = ""
	}
	for category := range categorySet {
		out.Categories = append(out.Categories, category)
	}
	sort.Slice(out.Categories, func(i, j int) bool { return out.Categories[i] < out.Categories[j] })
	if len(findings) > 0 {
		out.FindingsByLevel = scanfindings.CountFindingsByLevel(findings)
		out.FindingsByKind = CountFindingsByKind(findings)
		out.UnmappedCount = CountUnmappedSAST(findings)
		out.TopLocations = TopLocationsFromFindings(findings, boardTopLocationsStoreCap)
	} else if len(scans) == 1 {
		rollup := BuildBoardRollup(&scans[0])
		if rollup.HeadShort != "" {
			out.HeadShort = rollup.HeadShort
		}
		if len(rollup.FindingsByLevel) > 0 {
			out.FindingsByLevel = rollup.FindingsByLevel
		}
		if len(rollup.FindingsByKind) > 0 {
			out.FindingsByKind = rollup.FindingsByKind
		}
		if rollup.UnmappedSAST > 0 {
			out.UnmappedCount = rollup.UnmappedSAST
		}
		if len(rollup.TopLocations) > 0 {
			out.TopLocations = rollup.TopLocations
		}
	}
	if len(warnings) > 0 {
		out.WarningSummary = SummarizeWarnings(warnings)
	} else if len(scans) == 1 {
		out.WarningSummary = scans[0].WarningSummary
	}
	return out
}

func aggregateAssessmentStatus(statuses map[api.CodeScanStatus]bool) api.CodeScanStatus {
	for _, status := range api.CodeScanStatusByAssessmentPriority() {
		if statuses[status] {
			return status
		}
	}
	return api.CodeScanStatusPending
}

// LatestAssessmentForPaths exposes the aggregate view to board projections.
func (c *CoordinatorImpl) LatestAssessmentForPaths(ctx context.Context, canonicalPaths []string) (AssessmentView, error) {
	if c == nil || c.reads == nil {
		return AssessmentView{}, fmt.Errorf("scan coordinator not configured")
	}
	return c.findings.AssessmentView(ctx, canonicalPaths)
}

// coverageRank orders coverage from what proves least to what proves most;
// an assessment's coverage is its weakest member's.
func coverageRank(status api.ScanCoverageStatus) int {
	switch status {
	case api.ScanCoverageUnavailable:
		return 0
	case api.ScanCoveragePartial:
		return 1
	case api.ScanCoverageBounded:
		return 2
	case api.ScanCoverageComplete:
		return 3
	default:
		return -1
	}
}
