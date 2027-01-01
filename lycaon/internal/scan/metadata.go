package scan

import (
	"context"
	"encoding/json"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// metadata reads lifecycle and authority facts without raw results or findings.
func (s *FindingStore) metadata(ctx context.Context, ids []string) ([]api.CodeScan, error) {
	return metadataWith(ctx, s.tx.queries, ids)
}

func metadataWith(ctx context.Context, q *db.Queries, ids []string) ([]api.CodeScan, error) {
	rows, err := q.ScanMetadata(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]api.CodeScan, 0, len(rows))
	for _, row := range rows {
		scan, err := scanMetadata(row)
		if err != nil {
			return nil, err
		}
		out = append(out, scan)
	}
	return out, nil
}

func scanMetadata(row db.ScanMetadataRow) (api.CodeScan, error) {
	s := api.CodeScan{
		ID: row.ID, CanonicalPath: row.CanonicalPath, ScannerID: db.StringFromNull(row.ScannerID),
		Status: api.CodeScanStatus(row.Status), HeadSHA: row.HeadSha, SourceSnapshotID: row.SourceSnapshotID,
		Trigger: api.ScanTrigger(row.Trigger), Error: db.StringFromNull(row.Error),
		AssessmentID: row.AssessmentID, CoverageStatus: api.ScanCoverageStatus(row.CoverageStatus),
		FindingSetID: row.FindingSetID, ExecutionFingerprint: row.ExecutionFingerprint,
		FingerprintScheme: row.FingerprintScheme, FailureCode: row.FailureCode,
	}
	createdAt, err := db.ParseTime(row.CreatedAt)
	if err != nil {
		return s, damaged(row.ID, "creation time", err)
	}
	s.CreatedAt = createdAt
	if row.StartedAt.Valid {
		at, err := db.ParseTime(row.StartedAt.String)
		if err != nil {
			return s, damaged(row.ID, "start time", err)
		}
		s.StartedAt = &at
	}
	if row.CompletedAt.Valid {
		at, err := db.ParseTime(row.CompletedAt.String)
		if err != nil {
			return s, damaged(row.ID, "end time", err)
		}
		s.CompletedAt = &at
	}
	if row.LongRunningAt.Valid {
		at, err := db.ParseTime(row.LongRunningAt.String)
		if err != nil {
			return s, damaged(row.ID, "long-running time", err)
		}
		s.LongRunningAt = &at
		s.LongRunning = true
	}
	for _, field := range []struct {
		name   string
		raw    string
		target any
	}{
		{"categories", row.CategoriesJson, &s.Categories},
		{"execution manifest", row.ExecutionManifestJson, &s.ExecutionManifest},
		{"runtime", row.RuntimeJson, &s.Runtime},
	} {
		if field.raw != "" {
			if err := json.Unmarshal([]byte(field.raw), field.target); err != nil {
				return s, damaged(row.ID, field.name, err)
			}
		}
	}
	return s, nil
}
