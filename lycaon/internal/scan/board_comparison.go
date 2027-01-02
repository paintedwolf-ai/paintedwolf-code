package scan

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// refreshBoardComparisons publishes comparisons alongside the assessment change.
func refreshBoardComparisons(ctx context.Context, q *db.Queries, series *SeriesStore, scanID string) error {
	scopes, err := q.ScanAssessmentScopes(ctx, scanID)
	if err != nil {
		return err
	}
	for _, scope := range scopes {
		if err := refreshBoardComparisonsForPath(ctx, q, series, db.BoardAssessmentCandidatesParams{
			CanonicalPath: scope.CanonicalPath, AllowedPathsJson: scope.AllowedPathsJson,
		}); err != nil {
			return err
		}
	}
	return nil
}

func refreshBoardComparisonsForPath(ctx context.Context, q *db.Queries, series *SeriesStore, scope db.BoardAssessmentCandidatesParams) error {
	assessments, err := q.BoardAssessmentCandidates(ctx, scope)
	if err != nil {
		return err
	}
	var complete [][]api.CodeScan
	for _, assessment := range assessments {
		bindings, err := q.ListAssessmentScanBindings(ctx, []string{assessment.ID})
		if err != nil {
			return err
		}
		ids := make([]string, 0, len(bindings))
		for _, b := range bindings {
			ids = append(ids, b.ScanID)
		}
		rows, err := q.ScanMetadata(ctx, ids)
		if err != nil {
			return err
		}
		members := make([]api.CodeScan, 0, len(rows))
		damagedAssessment := false
		for _, row := range rows {
			member, err := scanMetadata(row)
			if db.IsDamaged(err) {
				damagedAssessment = true
				break
			}
			if err != nil {
				return err
			}
			members = append(members, member)
		}
		if damagedAssessment {
			continue
		}
		var required []string
		if err := json.Unmarshal([]byte(assessment.RequiredScannersJson), &required); err != nil {
			return err
		}
		isComplete, _, err := assessmentEstablishesAuthority(ctx, q, series, assessment.ID, required, members)
		if db.IsDamaged(err) {
			continue
		}
		if err != nil {
			return err
		}
		if isComplete {
			complete = append(complete, members)
		}
	}
	if len(complete) < 2 {
		return nil
	}
	for _, current := range complete[0] {
		for _, previous := range complete[1] {
			if previous.CanonicalPath != current.CanonicalPath || previous.ScannerID != current.ScannerID || validateComparison(&previous, &current) != nil {
				continue
			}
			_, err := q.GetBoardComparison(ctx, db.GetBoardComparisonParams{OldSetID: previous.FindingSetID, NewSetID: current.FindingSetID})
			if db.IsNoRows(err) {
				_, err = comparisonProjection(ctx, q, &previous, &current)
			}
			if err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// BoardComparison only reads a committed projection; opening never computes a diff.
func (c *CoordinatorImpl) BoardComparison(ctx context.Context, oldScan, newScan api.CodeScan) (*Comparison, error) {
	if err := validateComparison(&oldScan, &newScan); err != nil {
		return nil, err
	}
	raw, err := c.reads.tx.queries.GetBoardComparison(ctx, db.GetBoardComparisonParams{
		OldSetID: oldScan.FindingSetID, NewSetID: newScan.FindingSetID,
	})
	if err != nil {
		return nil, err
	}
	var response Comparison
	if err := json.Unmarshal([]byte(raw), &response); err != nil {
		return nil, err
	}
	return &response, nil
}
