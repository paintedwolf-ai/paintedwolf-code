package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	scanignore "github.com/lycaon/lycaon/internal/scan/ignores"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// DamagedError names the part of a stored scan that cannot be decoded. It never
// means that the scan found nothing.
type DamagedError struct {
	ScanID string
	Part   string
	Err    error
}

func (e *DamagedError) Error() string {
	return fmt.Sprintf("scan %s %s: %v: %v", e.ScanID, e.Part, db.ErrDamaged, e.Err)
}

func (e *DamagedError) Unwrap() []error { return []error{db.ErrDamaged, e.Err} }

// UnreadScansError accompanies a listing and names the scans with a damaged part.
// One of them is still in the listing when its result and its facts are sound.
type UnreadScansError struct {
	ScanIDs []string
	Err     error
}

func (e *UnreadScansError) with(scanID string, err error) *UnreadScansError {
	if e == nil {
		e = &UnreadScansError{}
	}
	e.ScanIDs = append(e.ScanIDs, scanID)
	e.Err = errors.Join(e.Err, err)
	return e
}

func (e *UnreadScansError) Error() string { return e.Err.Error() }

func (e *UnreadScansError) Unwrap() error { return e.Err }

func damaged(scanID, part string, err error) error {
	return &DamagedError{ScanID: scanID, Part: part, Err: err}
}

// decodeStored decodes a stored JSON value. An empty value leaves target alone.
func decodeStored(scanID, part, raw string, target any) error {
	if raw == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(raw), target); err != nil {
		return damaged(scanID, part, err)
	}
	return nil
}

// storedPart is one encoded column of a scan's state.
type storedPart struct {
	name   string
	raw    *string
	decode func(raw string) error
	// none is stored when an ended scan drops a part that cannot be decoded.
	none string
}

func jsonPart(name string, raw *string, target any, none string) storedPart {
	return storedPart{name: name, raw: raw, none: none, decode: func(raw string) error {
		return json.Unmarshal([]byte(raw), target)
	}}
}

func timePart(name string, raw *string, set func(time.Time), none string) storedPart {
	return storedPart{name: name, raw: raw, none: none, decode: func(raw string) error {
		at, err := db.ParseTime(raw)
		if err == nil {
			set(at)
		}
		return err
	}}
}

// decodeParts decodes every part it can and returns the damage of the others.
func decodeParts(scanID string, parts []storedPart) error {
	var errs []error
	for _, part := range parts {
		if *part.raw == "" {
			continue
		}
		if err := part.decode(*part.raw); err != nil {
			errs = append(errs, damaged(scanID, part.name, err))
		}
	}
	return errors.Join(errs...)
}

// dropDamaged empties the parts that cannot be decoded and reports whether
// there were any. The log keeps which part it was and its size, not its content.
func dropDamaged(ctx context.Context, scanID string, parts []storedPart) bool {
	dropped := false
	for _, part := range parts {
		if *part.raw == "" || part.decode(*part.raw) == nil {
			continue
		}
		slog.WarnContext(ctx, "empty damaged part of ended scan", "scan_id", scanID, "part", part.name, "bytes", len(*part.raw))
		*part.raw = part.none
		dropped = true
	}
	return dropped
}

// stateParts lists the encoded columns of row that scan's state is read from.
func stateParts(row *db.CodeScans, scan *api.CodeScan) []storedPart {
	optional := func(target **time.Time) func(time.Time) {
		return func(at time.Time) { *target = &at }
	}
	return []storedPart{
		jsonPart("categories", &row.CategoriesJson, &scan.Categories, "[]"),
		jsonPart("runtime", &row.RuntimeJson, &scan.Runtime, ""),
		jsonPart("progress", &row.ProgressJson, &scan.Progress, ""),
		timePart("creation time", &row.CreatedAt, func(at time.Time) { scan.CreatedAt = at }, timelayout.Format(time.Now().UTC())),
		timePart("start time", &row.StartedAt.String, optional(&scan.StartedAt), ""),
		timePart("long-running time", &row.LongRunningAt.String, optional(&scan.LongRunningAt), ""),
		timePart("end time", &row.CompletedAt.String, optional(&scan.CompletedAt), ""),
		timePart("heartbeat time", &row.HeartbeatAt.String, optional(&scan.HeartbeatAt), ""),
		timePart("lease time", &row.LeaseExpiresAt.String, optional(&scan.LeaseExpiresAt), ""),
	}
}

// factParts lists the encoded columns of facts. A worker's scan whose worker
// cannot be read stays a worker's scan.
func factParts(facts *db.GetScanRunFactsRow, scan *api.CodeScan, worker **WorkerSource) []storedPart {
	return []storedPart{
		jsonPart("target files", &facts.TargetPathsJson, &scan.TargetPaths, "[]"),
		jsonPart("deleted files", &facts.DeletedPathsJson, &scan.DeletedPaths, "[]"),
		jsonPart("execution manifest", &facts.ExecutionManifestJson, &scan.ExecutionManifest, "{}"),
		jsonPart("worker", &facts.WorkerSourceJson, worker, "{}"),
	}
}

// dropDamagedState empties what cannot be read of a scan that ends without
// a result, so that everybody can read how it ended.
func dropDamagedState(ctx context.Context, q *db.Queries, id string) error {
	row, err := q.GetCodeScan(ctx, id)
	if err != nil {
		return err
	}
	if status := api.CodeScanStatus(row.Status); !status.IsTerminal() || status == api.CodeScanStatusComplete {
		return fmt.Errorf("scan %s is %s: only a scan that ended without a result drops damaged parts", id, status)
	}
	var scan api.CodeScan
	if dropDamaged(ctx, id, stateParts(&row, &scan)) {
		if err := q.ReplaceScanState(ctx, db.ReplaceScanStateParams{
			CategoriesJson: row.CategoriesJson, RuntimeJson: row.RuntimeJson, ProgressJson: row.ProgressJson,
			CreatedAt: row.CreatedAt, StartedAt: db.NullString(row.StartedAt.String),
			LongRunningAt: db.NullString(row.LongRunningAt.String), HeartbeatAt: db.NullString(row.HeartbeatAt.String),
			LeaseExpiresAt: db.NullString(row.LeaseExpiresAt.String), ID: id,
		}); err != nil {
			return err
		}
	}
	facts, err := q.GetScanRunFacts(ctx, id)
	if err != nil {
		return fmt.Errorf("scan %s authority facts: %w", id, err)
	}
	var worker *WorkerSource
	if dropDamaged(ctx, id, factParts(&facts, &scan, &worker)) {
		if err := q.ReplaceScanRunFacts(ctx, db.ReplaceScanRunFactsParams{
			TargetPathsJson: facts.TargetPathsJson, DeletedPathsJson: facts.DeletedPathsJson,
			ExecutionManifestJson: facts.ExecutionManifestJson, WorkerSourceJson: facts.WorkerSourceJson, ScanID: id,
		}); err != nil {
			return err
		}
	}
	return nil
}

// codeScanFromRow maps a row's state and, once the scan is complete, its
// result. A status change of an open scan therefore never depends on a result.
// Beside an error it returns what the row still holds.
func codeScanFromRow(row db.CodeScans) (*api.CodeScan, error) {
	scan, err := scanStateFromRow(row)
	if scan.Status == api.CodeScanStatusComplete {
		err = errors.Join(err, decodeScanResult(row, scan))
	}
	return scan, err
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
		ScanClaim: api.ScanClaim{
			ClaimedBy:  db.StringFromNull(r.ClaimedBy),
			ClaimToken: db.StringFromNull(r.ClaimToken),
			Attempt:    int(r.Attempt),
		},
		Trigger: api.ScanTrigger(r.Trigger),
		Error:   db.StringFromNull(r.Error),

		SupportedQueryFilters: QueryFilterNames(),
	}
	err := decodeParts(r.ID, stateParts(&r, &scan))
	scan.LongRunning = scan.LongRunningAt != nil
	return &scan, err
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
		storedCount := stored.FindingsStored
		if storedCount == 0 {
			storedCount = len(stored.Findings)
		}
		scan.FindingsStored = new(storedCount)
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
