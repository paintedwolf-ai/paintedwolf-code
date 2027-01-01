package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func FindingIdentity(f api.SecurityFinding) string {
	return strings.TrimSpace(f.Fingerprints.Primary)
}

// Stable ordering makes writes independent of map iteration.
func SortFindingsByIdentity(findings []api.SecurityFinding) {
	sort.SliceStable(findings, func(i, j int) bool {
		return FindingIdentity(findings[i]) < FindingIdentity(findings[j])
	})
}

// FindingHistory is what one scan changes in a series' history. Only
// Introduced and Fixed are events: they are counted, listed and announced. The
// others move the ledger row alone.
type FindingHistory struct {
	Introduced []api.SecurityFinding
	// Fixed are findings the scan proves gone.
	Fixed []api.SecurityFinding
	// Unseen are findings the scan did not report and cannot speak for.
	Unseen []api.SecurityFinding
	// Returned are findings reported again after they were only unseen.
	Returned []api.SecurityFinding
	// Confirmed are fixed findings proven gone again, under a new execution
	// identity.
	Confirmed []api.SecurityFinding
}

// RecordFindingHistory commits history, ledger projection, and notification
// together.
func (s *FindingStore) RecordFindingHistory(ctx context.Context, scan *api.CodeScan, history FindingHistory, at time.Time) error {
	batches := []struct {
		event    string
		findings []api.SecurityFinding
		project  func(context.Context, *db.Queries, *api.CodeScan, api.SecurityFinding, string) error
	}{
		{findingEventIntroduced, history.Introduced, projectIntroduced},
		{"", history.Returned, projectReturned},
		{findingEventFixed, history.Fixed, projectFixed},
		{"", history.Confirmed, projectFixed},
		{"", history.Unseen, projectUnseen},
	}
	total := 0
	for _, batch := range batches {
		total += len(batch.findings)
	}
	if s == nil || scan == nil || total == 0 {
		return nil
	}
	stamp := timelayout.Format(at.UTC())
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		for _, batch := range batches {
			for _, finding := range batch.findings {
				id := FindingIdentity(finding)
				if id == "" {
					continue
				}
				if err := batch.project(ctx, qtx, scan, finding, stamp); err != nil {
					return err
				}
				if batch.event == "" {
					continue
				}
				raw, err := literaljson.Marshal(finding)
				if err != nil {
					return err
				}
				if err := qtx.InsertScanFindingEvent(ctx, db.InsertScanFindingEventParams{
					CanonicalPath: scan.CanonicalPath, ScannerID: scan.ScannerID, Fingerprint: id,
					Event: batch.event, SnapshotID: scan.SourceSnapshotID, ScanID: scan.ID, ObservedAt: stamp, FindingJson: string(raw),
				}); err != nil {
					return err
				}
			}
		}
		// Clear the applied ignore digest so the next read applies ignores to new rows.
		if err := qtx.PutScanIgnoreDigest(ctx, db.PutScanIgnoreDigestParams{
			CanonicalPath: scan.CanonicalPath,
			Digest:        "",
			AppliedAt:     stamp,
		}); err != nil {
			return err
		}
		return s.tx.emitScanTx(ctx, tx, scan.ID)
	})
}

// Current presence survives repeated snapshots and includes ignored findings.
func (s *FindingStore) OpenFindings(ctx context.Context, canonicalPath, scannerID string) (map[string]api.SecurityFinding, error) {
	return presentFindings(ctx, s.tx.queries, canonicalPath, scannerID)
}

func presentFindings(ctx context.Context, q *db.Queries, canonicalPath, scannerID string) (map[string]api.SecurityFinding, error) {
	out := make(map[string]api.SecurityFinding)
	for offset := int64(0); ; offset += MaxLedgerPageSize {
		rows, err := q.ListPresentScanFindings(ctx, db.ListPresentScanFindingsParams{
			CanonicalPath: canonicalPath, ScannerID: scannerID, PageLimit: MaxLedgerPageSize, PageOffset: offset,
		})
		if err != nil {
			return nil, fmt.Errorf("read present findings: %w", err)
		}
		for _, row := range rows {
			var finding api.SecurityFinding
			if err := json.Unmarshal([]byte(row.FindingJson), &finding); err != nil {
				return nil, fmt.Errorf("decode present finding %s: %w", row.Fingerprint, err)
			}
			out[row.Fingerprint] = finding
		}
		if len(rows) < MaxLedgerPageSize {
			return out, nil
		}
	}
}

// Results include the boundary timestamp and run newest first.
func (s *FindingStore) FixedFindingsSince(ctx context.Context, canonicalPath, scannerID string, since time.Time) ([]api.SecurityFinding, error) {
	rows, err := s.tx.queries.ListScanFindingEventsSince(ctx, db.ListScanFindingEventsSinceParams{
		CanonicalPath: canonicalPath, ScannerID: scannerID, Event: findingEventFixed, ObservedAt: timelayout.Format(since.UTC()),
	})
	if err != nil {
		return nil, err
	}
	out := make([]api.SecurityFinding, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		var finding api.SecurityFinding
		if err := decodeStored(rows[i].ScanID, "fixed finding", rows[i].FindingJson, &finding); err != nil {
			return nil, err
		}
		at, err := db.ParseTime(rows[i].ObservedAt)
		if err != nil {
			return nil, damaged(rows[i].ScanID, "time of a fixed finding", err)
		}
		finding.History = &api.SecurityFindingHistory{IntroducedAt: at, IntroducedSnapshotID: rows[i].SnapshotID, IntroducedScanID: rows[i].ScanID}
		out = append(out, finding)
	}
	return out, nil
}

func attachFindingHistory(ctx context.Context, q *db.Queries, canonicalPath, scannerID string, findings []api.SecurityFinding) error {
	if len(findings) == 0 || strings.TrimSpace(scannerID) == "" {
		return nil
	}
	rows, err := q.ListScanFindingIntroductions(ctx, db.ListScanFindingIntroductionsParams{
		CanonicalPath: canonicalPath, ScannerID: scannerID,
	})
	if err != nil {
		return err
	}
	byFingerprint := make(map[string]api.SecurityFindingHistory, len(rows))
	for _, row := range rows {
		at, ok := row.IntroducedAt.(string)
		if !ok {
			return damaged(row.ScanID, "time of a new finding", fmt.Errorf("stored as %T", row.IntroducedAt))
		}
		when, err := db.ParseTime(at)
		if err != nil {
			return damaged(row.ScanID, "time of a new finding", err)
		}
		byFingerprint[row.Fingerprint] = api.SecurityFindingHistory{
			IntroducedAt: when, IntroducedSnapshotID: row.SnapshotID, IntroducedScanID: row.ScanID,
		}
	}
	for i := range findings {
		if history, ok := byFingerprint[FindingIdentity(findings[i])]; ok {
			h := history
			findings[i].History = &h
		}
	}
	return nil
}

// BlobFindings reads the findings cached for one file's bytes, named by the
// manifest entry's content id, under one execution identity.
func (s *FindingStore) BlobFindings(ctx context.Context, executionFingerprint, contentID, targetPath string) ([]api.SecurityFinding, bool, error) {
	raw, err := s.tx.queries.GetScanBlobFindings(ctx, db.GetScanBlobFindingsParams{
		ExecutionFingerprint: executionFingerprint, ContentID: contentID, TargetPath: targetPath,
	})
	if db.IsNoRows(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var findings []api.SecurityFinding
	if err := json.Unmarshal([]byte(raw), &findings); err != nil {
		return nil, false, err
	}
	return findings, true, nil
}

// CachedFileResult includes the path because rule applicability may depend on it.
type CachedFileResult struct {
	ContentID string
	Path      string
	Findings  []api.SecurityFinding
}

// SaveBlobFindings commits a bounded page, including verified clean results.
func (s *FindingStore) SaveBlobFindings(ctx context.Context, executionFingerprint string, files []CachedFileResult, at time.Time) error {
	return s.tx.inTx(ctx, func(q *db.Queries, _ *sql.Tx) error {
		for _, file := range files {
			findings := file.Findings
			if findings == nil {
				findings = []api.SecurityFinding{}
			}
			SortFindingsByIdentity(findings)
			raw, err := literaljson.Marshal(findings)
			if err != nil {
				return err
			}
			if err := q.UpsertScanBlobFindings(ctx, db.UpsertScanBlobFindingsParams{
				ExecutionFingerprint: executionFingerprint, ContentID: file.ContentID, TargetPath: file.Path,
				FindingsJson: string(raw), CreatedAt: timelayout.Format(at.UTC()),
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// IntroducedSince counts the findings introduced across canonicalPaths at or
// after since with a level at or above minLevel. An undecodable finding row
// returns an error instead of being skipped.
func (s *FindingStore) IntroducedSince(ctx context.Context, canonicalPaths []string, since time.Time, minLevel api.FindingLevel) (int, error) {
	paths := uniqueNonEmptyPaths(canonicalPaths)
	observedAt := timelayout.Format(since.UTC())
	count := 0
	for _, canonicalPath := range paths {
		rows, err := s.tx.queries.ListScanFindingIntroductionsSince(ctx, db.ListScanFindingIntroductionsSinceParams{
			CanonicalPath: canonicalPath, ObservedAt: observedAt,
		})
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			var finding api.SecurityFinding
			if err := json.Unmarshal([]byte(row.FindingJson), &finding); err != nil {
				return 0, fmt.Errorf("decode introduced finding %s in %s: %w: %w", row.Fingerprint, canonicalPath, db.ErrDamaged, err)
			}
			// Lower rank is more severe.
			if api.FindingLevelRank(finding.Level) <= api.FindingLevelRank(minLevel) {
				count++
			}
		}
	}
	return count, nil
}
