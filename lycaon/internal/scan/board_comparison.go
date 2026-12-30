package scan

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// refreshBoardComparisons publishes comparisons alongside the assessment change.
func refreshBoardComparisons(ctx context.Context, q *db.Queries, series *SeriesStore, scanID string) error {
	paths, err := q.ScanAssessmentCanonicalPaths(ctx, scanID)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		rows, err := q.ScanMetadata(ctx, []string{scanID})
		if err != nil || len(rows) == 0 {
			return err
		}
		paths = []string{rows[0].CanonicalPath}
	}
	for _, canonicalPath := range paths {
		if err := refreshBoardComparisonsForPath(ctx, q, series, canonicalPath); err != nil {
			return err
		}
	}
	return nil
}

func refreshBoardComparisonsForPath(ctx context.Context, q *db.Queries, series *SeriesStore, canonicalPath string) error {
	assessments, err := q.ComparisonAssessmentCandidates(ctx, canonicalPath)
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
		for _, row := range rows {
			member, err := scanMetadata(row)
			if err != nil {
				return err
			}
			members = append(members, member)
		}
		var required []string
		if err := json.Unmarshal([]byte(assessment.RequiredScannersJson), &required); err != nil {
			return err
		}
		isComplete, _, err := assessmentEstablishesAuthority(ctx, q, series, assessment.ID, required, members)
		if errors.Is(err, ErrCorruptPassRoots) {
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
		for _, priorMembers := range complete[1:] {
			matched := false
			for _, previous := range priorMembers {
				if previous.CanonicalPath != current.CanonicalPath || previous.ScannerID != current.ScannerID || validateComparison(&previous, &current) != nil {
					continue
				}
				matched = true
				if _, err := q.GetBoardComparison(ctx, db.GetBoardComparisonParams{OldSetID: previous.FindingSetID, NewSetID: current.FindingSetID}); err == nil {
					break
				} else if !db.IsNoRows(err) {
					return err
				}
				if _, err := comparisonProjection(ctx, q, &previous, &current); err != nil {
					return err
				}
				break
			}
			if matched {
				break
			}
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
