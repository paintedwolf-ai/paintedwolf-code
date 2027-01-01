package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ClaimNext atomically claims the oldest pending scan for the runner, passing
// over the scans in except. A scan that cannot be read is a DamagedError and
// stays pending until the caller ends it.
func (s *RunStore) ClaimNext(ctx context.Context, except ...string) (*api.CodeScan, error) {
	tx, err := s.tx.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.tx.queries.WithTx(tx)
	id, err := nextClaimable(ctx, qtx, except)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	n, err := qtx.ClaimPendingScan(ctx, db.ClaimPendingScanParams{
		ClaimedBy: db.NullString("local-scan-runner"), ClaimToken: db.NullString(uuid.NewString()),
		HeartbeatAt:    db.NullString(timelayout.Format(now)),
		LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(ScanClaimLease))), ID: id,
	})
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrNoPendingScans
	}
	if err := s.tx.emitScanTx(ctx, tx, id); err != nil {
		return nil, err
	}
	row, err := qtx.GetCodeScan(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load claimed scan: %w", err)
	}
	claimed, err := codeScanFromRow(row)
	if err != nil {
		return nil, err
	}
	if _, err := hydrateScanFacts(ctx, qtx, claimed); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	s.tx.notify()
	return claimed, nil
}

func nextClaimable(ctx context.Context, q *db.Queries, except []string) (string, error) {
	catalog, err := scancatalog.LoadScannerConfig()
	if err != nil {
		return "", fmt.Errorf("load scanner catalog: %w", err)
	}
	rows, err := q.ListClaimableScans(ctx)
	if err != nil {
		return "", err
	}
	claimLast := catalog.ClaimLastScannerIDs()
	last := ""
	for _, row := range rows {
		if slices.Contains(except, row.ID) {
			continue
		}
		if !slices.Contains(claimLast, row.ScannerID.String) {
			return row.ID, nil
		}
		if last == "" {
			last = row.ID
		}
	}
	if last == "" {
		return "", ErrNoPendingScans
	}
	return last, nil
}

// CountRunning returns the number of in-flight scans.
func (s *RunStore) CountRunning(ctx context.Context) (int, error) {
	n, err := s.tx.queries.CountRunningScans(ctx)
	return int(n), err
}

func (s *RunStore) SetExecutionPolicy(ctx context.Context, claimed *api.CodeScan, policy scancatalog.RuntimePolicy, startedAt time.Time) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("scan claim token required")
	}
	norm := policy.Normalized()
	apiPolicy := api.ScanRuntimePolicy{
		SoftLimitMs: norm.SoftLimitSec * 1000,
		HardLimitMs: norm.HardLimitSec * 1000,
		CPUUnits:    norm.CPUUnits,
		Parallelism: norm.Parallelism,
	}
	raw, err := json.Marshal(apiPolicy)
	if err != nil {
		return false, err
	}
	return s.tx.casInTx(ctx, claimed.ID, func(qtx *db.Queries) (int64, error) {
		return qtx.SetScanExecutionPolicy(ctx, db.SetScanExecutionPolicyParams{
			RuntimeJson: string(raw), StartedAt: db.NullString(timelayout.Format(startedAt.UTC())),
			ID: claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
		})
	})
}

func (s *RunStore) MarkLongRunning(ctx context.Context, claimed *api.CodeScan, at time.Time) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("scan claim token required")
	}
	return s.tx.casInTx(ctx, claimed.ID, func(qtx *db.Queries) (int64, error) {
		return qtx.MarkScanLongRunning(ctx, db.MarkScanLongRunningParams{
			LongRunningAt: db.NullString(timelayout.Format(at.UTC())), ID: claimed.ID,
			ClaimToken: db.NullString(claimed.ClaimToken),
		})
	})
}

// MarkProgress commits progress, summary, and event only for the active claim.
func (s *RunStore) MarkProgress(ctx context.Context, claimed *api.CodeScan, progress api.ScanProgress) error {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return fmt.Errorf("scan claim token required")
	}
	raw, err := json.Marshal(progress)
	if err != nil {
		return err
	}
	won, err := s.tx.casInTx(ctx, claimed.ID, func(qtx *db.Queries) (int64, error) {
		return qtx.SetScanProgress(ctx, db.SetScanProgressParams{
			ProgressJson: string(raw), ID: claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
		})
	})
	if err == nil && won {
		claimed.Progress = &progress
	}
	return err
}

// MarkDelta records what a path-scoped scan changed against its base.
func (s *RunStore) MarkDelta(ctx context.Context, claimed *api.CodeScan, delta api.ScanDelta) error {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return fmt.Errorf("scan claim token required")
	}
	raw, err := json.Marshal(delta)
	if err != nil {
		return err
	}
	_, err = s.tx.queries.SetScanDelta(ctx, db.SetScanDeltaParams{
		DeltaJson: string(raw), ID: claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
	})
	if err == nil {
		claimed.Delta = &delta
	}
	return err
}

// BaseSnapshotID is the generation a path-scoped scan's targets were diffed
// from; empty for a full pass or a caller-supplied path list.
func (s *RunStore) BaseSnapshotID(ctx context.Context, scanID string) (string, error) {
	base, err := s.tx.queries.GetScanBaseSnapshot(ctx, strings.TrimSpace(scanID))
	if db.IsNoRows(err) {
		return "", nil
	}
	return base, err
}

// MarkComplete atomically commits a result for the active claim.
func (s *RunStore) MarkComplete(ctx context.Context, claimed *api.CodeScan, result *scanoutput.Result) (bool, error) {
	if claimed == nil || strings.TrimSpace(claimed.ID) == "" || strings.TrimSpace(claimed.ClaimToken) == "" {
		return false, fmt.Errorf("scan claim token required")
	}
	if result == nil {
		result = &scanoutput.Result{}
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	return s.FinalizeCompleteJSON(
		ctx,
		claimed,
		resultJSON,
		result.Findings,
		result.Warnings,
		scanoutput.CoverageForResult(result, claimed.SourceCaptureQuality, claimed.SourceAdmissionMode),
	)
}

// MarkPendingSuperseded redirects consumers to compatible evidence.
func (s *RunStore) MarkPendingSuperseded(ctx context.Context, id, replacementScanID string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, fmt.Errorf("scan id required")
	}
	replacementScanID = strings.TrimSpace(replacementScanID)
	if replacementScanID == "" {
		return false, fmt.Errorf("replacement scan id required")
	}
	won := false
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		source, err := qtx.GetCodeScan(ctx, id)
		if err != nil {
			return err
		}
		replacement, err := qtx.GetCodeScan(ctx, replacementScanID)
		if err != nil {
			return fmt.Errorf("load replacement scan %s: %w", replacementScanID, err)
		}
		if id == replacementScanID || source.CanonicalPath != replacement.CanonicalPath ||
			source.ScannerID != replacement.ScannerID || source.ReuseKey != replacement.ReuseKey ||
			(source.SourceSnapshotID != api.SourceSnapshotWarming && source.SourceSnapshotID != replacement.SourceSnapshotID) {
			return fmt.Errorf("replacement scan %s is not execution-compatible with %s", replacementScanID, id)
		}
		changed, err := qtx.MarkPendingScanSuperseded(ctx, db.MarkPendingScanSupersededParams{
			Error:             db.NullString(scanSupersededMessage),
			ReplacementScanID: replacementScanID,
			CompletedAt:       db.NullString(timelayout.Format(time.Now().UTC())),
			ID:                id,
		})
		if err != nil || changed != 1 {
			return err
		}
		if err := recordNoResult(ctx, qtx, id, api.CodeScanStatusSuperseded, "SCAN_SUPERSEDED", scanSupersededMessage); err != nil {
			return err
		}
		if err := qtx.TransferWorkflowScanBindings(ctx, db.TransferWorkflowScanBindingsParams{
			ReplacementID: replacementScanID, SourceID: id,
		}); err != nil {
			return err
		}
		waiting, err := qtx.ListScanSessionIDs(ctx, id)
		if err != nil {
			return err
		}
		// The replaced scan ends for the sessions that asked for it before they
		// move to the replacement.
		if err := recordScanTaskTx(ctx, qtx, tx, id, api.CodeScanStatusSuperseded); err != nil {
			return err
		}
		if err := qtx.TransferSessionScanBindings(ctx, db.TransferSessionScanBindingsParams{
			ReplacementID: replacementScanID, SourceID: id,
		}); err != nil {
			return err
		}
		if err := attachTransferredScanAudienceTx(ctx, qtx, tx, replacementScanID); err != nil {
			return err
		}
		// A replacement that already ended has no transition of its own left.
		if replacement.CompletedAt.Valid {
			for _, sessionID := range waiting {
				if err := owedresults.OpenTx(ctx, tx, sessionID, owedresults.Occurrence{
					Kind: owedresults.KindScan, SourceID: replacementScanID,
				}, time.Now().UTC()); err != nil {
					return err
				}
			}
		}
		if err := qtx.TransferAssessmentScanBindings(ctx, db.TransferAssessmentScanBindingsParams{
			ReplacementID: replacementScanID, SourceID: id,
		}); err != nil {
			return err
		}
		if replacement.SourceSnapshotID != api.SourceSnapshotWarming {
			if err := qtx.BindPublishedAssessmentSnapshot(ctx, db.BindPublishedAssessmentSnapshotParams{
				SourceSnapshotID: replacement.SourceSnapshotID,
				ScanID:           replacementScanID,
			}); err != nil {
				return err
			}
		}
		if err := qtx.DeleteWorkflowScanBindings(ctx, id); err != nil {
			return err
		}
		if err := qtx.DeleteSessionScanBindings(ctx, id); err != nil {
			return err
		}
		if err := qtx.DeleteAssessmentScanBindings(ctx, id); err != nil {
			return err
		}
		won = true
		if err := s.tx.emitScanTx(ctx, tx, replacementScanID); err != nil {
			return err
		}
		return s.tx.endWithoutResultTx(ctx, tx, id, "SCAN_SUPERSEDED")
	})
	return won && err == nil, err
}

const (
	FailureUnreadable        = "SCAN_UNREADABLE"
	FailurePathsUnavailable  = "SCAN_PATHS_UNAVAILABLE"
	FailureDefinitionChanged = "SCAN_DEFINITION_CHANGED"
	FailureSelectionUnread   = "SCAN_SELECTION_UNREAD"
	FailureSourceUnavailable = "SCAN_SOURCE_UNAVAILABLE"
	FailureEngine            = "SCAN_ENGINE_FAILED"
	FailureTimeout           = "SCAN_ENGINE_TIMEOUT"
	FailureInterrupted       = "SCAN_INTERRUPTED"
	FailureIngest            = "SCAN_INGEST_FAILED"
	FailureCommit            = "SCAN_RESULT_COMMIT_FAILED"
)
