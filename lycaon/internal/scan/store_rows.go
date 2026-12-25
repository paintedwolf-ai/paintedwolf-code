package scan

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrUnreadable marks a stored scan that cannot be decoded. It never means
// that the scan found nothing.
var ErrUnreadable = errors.New("stored scan cannot be read")

func unreadable(scanID, part string, err error) error {
	return fmt.Errorf("scan %s %s: %w: %w", scanID, part, ErrUnreadable, err)
}

// decodeStored decodes a stored JSON value. An empty value leaves target alone.
func decodeStored(scanID, part, raw string, target any) error {
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), target); err != nil {
		return unreadable(scanID, part, err)
	}
	return nil
}

// codeScansFromRows maps complete rows, including their results.
func codeScansFromRows(rows []db.CodeScans) ([]api.CodeScan, error) {
	out := make([]api.CodeScan, 0, len(rows))
	for _, row := range rows {
		scan, err := codeScanFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, *scan)
	}
	return out, nil
}

// codeScanFromRow maps a row's state and, once the scan is complete, its
// result. A status change of an open scan therefore never depends on a result.
func codeScanFromRow(row db.CodeScans) (*api.CodeScan, error) {
	scan, err := scanStateFromRow(row)
	if err != nil {
		return nil, err
	}
	if scan.Status == api.CodeScanStatusComplete {
		if err := decodeScanResult(row, scan); err != nil {
			return nil, err
		}
	}
	return scan, nil
}

// scanStateFromRow maps everything but the result.
func scanStateFromRow(r db.CodeScans) (*api.CodeScan, error) {
	scan := api.CodeScan{
		ID:                r.ID,
		CanonicalPath:     r.CanonicalPath,
		Status:            api.CodeScanStatus(r.Status),
		DelegationID:      r.DelegationID,
		HeadSHA:           r.HeadSha,
		SourceSnapshotID:  r.SourceSnapshotID,
		ReplacementScanID: r.ReplacementScanID,
		ScannerID:         db.StringFromNull(r.ScannerID),
		ClaimedBy:         db.StringFromNull(r.ClaimedBy),
		ClaimToken:        db.StringFromNull(r.ClaimToken),
		Attempt:           int(r.Attempt),
		Trigger:           api.ScanTrigger(r.Trigger),
		Error:             db.StringFromNull(r.Error),

		SupportedQueryFilters: QueryFilterNames(),
	}
	for _, field := range []struct {
		part, raw string
		target    any
	}{
		{"categories", r.CategoriesJson, &scan.Categories},
		{"runtime", r.RuntimeJson, &scan.Runtime},
		{"progress", r.ProgressJson, &scan.Progress},
	} {
		if err := decodeStored(r.ID, field.part, field.raw, field.target); err != nil {
			return nil, err
		}
	}
	createdAt, err := db.ParseTime(r.CreatedAt)
	if err != nil {
		return nil, unreadable(r.ID, "creation time", err)
	}
	scan.CreatedAt = createdAt
	for _, field := range []struct {
		part   string
		raw    string
		target **time.Time
	}{
		{"start time", db.StringFromNull(r.StartedAt), &scan.StartedAt},
		{"long-running time", db.StringFromNull(r.LongRunningAt), &scan.LongRunningAt},
		{"end time", db.StringFromNull(r.CompletedAt), &scan.CompletedAt},
		{"heartbeat time", db.StringFromNull(r.HeartbeatAt), &scan.HeartbeatAt},
		{"lease time", db.StringFromNull(r.LeaseExpiresAt), &scan.LeaseExpiresAt},
	} {
		if field.raw == "" {
			continue
		}
		at, err := db.ParseTime(field.raw)
		if err != nil {
			return nil, unreadable(r.ID, field.part, err)
		}
		*field.target = &at
	}
	scan.LongRunning = scan.LongRunningAt != nil
	return &scan, nil
}

func decodeScanResult(r db.CodeScans, scan *api.CodeScan) error {
	if err := decodeStored(r.ID, "delta", r.DeltaJson, &scan.Delta); err != nil {
		return err
	}
	if err := decodeStored(r.ID, "guidance", db.StringFromNull(r.GuidanceJson), &scan.Guidance); err != nil {
		return err
	}
	var result scanoutput.Result
	if raw := db.StringFromNull(r.ResultJson); raw != "" {
		if err := decodeStored(r.ID, "result", raw, &result); err != nil {
			return err
		}
		scan.Result = json.RawMessage(raw)
		scan.FindingsCount = result.FindingsCount
	}
	if raw := db.StringFromNull(r.IngestJson); raw != "" {
		var stored IngestArtifacts
		if err := decodeStored(r.ID, "findings", raw, &stored); err != nil {
			return err
		}
		scan.Findings = stored.Findings
		scan.Ignored = scanignore.ToAPIIgnored(stored.Ignored)
		if stored.FindingsCount > 0 {
			scan.FindingsCount = stored.FindingsCount
		}
		scan.FindingsStored = stored.FindingsStored
		if scan.FindingsStored == 0 && len(stored.Findings) > 0 {
			scan.FindingsStored = len(stored.Findings)
		}
		scan.FindingsMerged = stored.FindingsMerged
		scan.FindingsByLevel = stored.FindingsByLevel
		scan.AgentBudget = stored.AgentBudget
		scan.ScanScope = stored.ScanScope
		scan.Warnings = stored.Warnings
	}
	if scan.Warnings == nil {
		scan.Warnings = result.Warnings
	}
	return nil
}
