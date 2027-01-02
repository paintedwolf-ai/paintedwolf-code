package scan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// BindPublishedSourceSnapshot replaces a warming source identity.
func (s *RunStore) BindPublishedSourceSnapshot(ctx context.Context, id string, snapshot sourcesnapshot.Snapshot) (*api.CodeScan, error) {
	id = strings.TrimSpace(id)
	if id == "" || strings.TrimSpace(snapshot.ID) == "" || snapshot.ID == api.SourceSnapshotWarming {
		return nil, fmt.Errorf("bind source snapshot requires id and published snapshot")
	}
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		changed, err := qtx.BindPublishedScanSnapshot(ctx, db.BindPublishedScanSnapshotParams{
			SourceSnapshotID: snapshot.ID,
			ID:               id,
		})
		if err != nil {
			return err
		}
		if changed == 0 {
			current, err := qtx.CodeScanSourceSnapshotID(ctx, id)
			if err != nil {
				return err
			}
			if current != snapshot.ID {
				return fmt.Errorf("scan %s is not awaiting a source snapshot", id)
			}
		}
		if err := qtx.BindPublishedAssessmentSnapshot(ctx, db.BindPublishedAssessmentSnapshotParams{
			SourceSnapshotID: snapshot.ID,
			ScanID:           id,
		}); err != nil {
			return err
		}
		if changed > 0 {
			if err := qtx.SetScanSourceFacts(ctx, db.SetScanSourceFactsParams{
				SourceCaptureQuality: string(snapshot.Quality),
				SourceAdmissionMode:  string(snapshot.AdmissionMode),
				ScanID:               id,
			}); err != nil {
				return err
			}
		}
		return s.tx.emitScanTx(ctx, tx, id)
	})
	if err != nil {
		return nil, err
	}
	return s.reads.Get(ctx, id)
}

// ErrAssessmentIdentityMismatch means an assessment id is already recorded
// over a different evaluation, such as another source generation.
var ErrAssessmentIdentityMismatch = errors.New("security assessment identity mismatch")

type AssessmentDraft struct {
	ID               string
	CanonicalPath    string
	SourceSnapshotID string
	// SnapshotPending leaves the snapshot to the assessment's own root, which
	// binds it once when it starts.
	SnapshotPending  bool
	RequiredScanners []string
	Target           TargetSelection
	Trigger          api.ScanTrigger
	CreatedAt        time.Time
}

func (s *RunStore) EnsureAssessment(ctx context.Context, draft AssessmentDraft) (string, error) {
	if s == nil || s.tx.db == nil {
		return "", fmt.Errorf("scan store not configured")
	}
	if strings.TrimSpace(draft.ID) == "" {
		draft.ID = uuid.NewString()
	}
	if draft.Target.Kind == "" {
		draft.Target.Kind = api.ScanTargetFull
	}
	if draft.Trigger == "" {
		draft.Trigger = api.ScanTriggerManual
	}
	if draft.CreatedAt.IsZero() {
		draft.CreatedAt = time.Now().UTC()
	}
	scanners := UniqueSortedStrings(draft.RequiredScanners)
	scannersJSON, err := literaljson.Marshal(scanners)
	if err != nil {
		return "", err
	}
	pathsJSON, err := literaljson.Marshal(NormalizeScanPaths(draft.Target.Paths))
	if err != nil {
		return "", err
	}
	deletedJSON, err := literaljson.Marshal(NormalizeScanPaths(draft.Target.DeletedPaths))
	if err != nil {
		return "", err
	}
	err = s.tx.inTx(ctx, func(qtx *db.Queries, _ *sql.Tx) error {
		if err := qtx.InsertSecurityAssessment(ctx, db.InsertSecurityAssessmentParams{
			ID: draft.ID, CanonicalPath: draft.CanonicalPath,
			SourceSnapshotID:     draft.SourceSnapshotID,
			RequiredScannersJson: string(scannersJSON),
			TargetKind:           string(draft.Target.Kind), TargetPathsJson: string(pathsJSON),
			DeletedPathsJson: string(deletedJSON), Trigger: string(draft.Trigger),
			CreatedAt: timelayout.Format(draft.CreatedAt),
		}); err != nil {
			return err
		}
		identity, err := qtx.GetSecurityAssessmentIdentity(ctx, draft.ID)
		if err != nil {
			return err
		}
		if identity.CanonicalPath != draft.CanonicalPath ||
			!draft.SnapshotPending && identity.SourceSnapshotID != draft.SourceSnapshotID ||
			identity.RequiredScannersJson != string(scannersJSON) ||
			identity.TargetKind != string(draft.Target.Kind) ||
			identity.TargetPathsJson != string(pathsJSON) ||
			identity.DeletedPathsJson != string(deletedJSON) ||
			identity.Trigger != string(draft.Trigger) {
			return fmt.Errorf("%w: %s", ErrAssessmentIdentityMismatch, draft.ID)
		}
		return nil
	})
	return draft.ID, err
}

func prepareScanFacts(scan *api.CodeScan, paths []string) error {
	if scan == nil {
		return fmt.Errorf("scan required")
	}
	if scan.AssessmentID == "" {
		scan.AssessmentID = uuid.NewString()
	}
	if scan.TargetKind == "" {
		if len(paths) == 0 {
			scan.TargetKind = api.ScanTargetFull
		} else {
			scan.TargetKind = api.ScanTargetPaths
		}
	}
	scan.TargetPaths = NormalizeScanPaths(paths)
	scan.DeletedPaths = NormalizeScanPaths(scan.DeletedPaths)
	manifest, fingerprint, scheme, err := normalizeExecutionIdentity(
		scan.ScannerID, scan.ExecutionManifest, scan.ExecutionFingerprint, scan.FingerprintScheme,
	)
	if err != nil {
		return err
	}
	scan.ExecutionManifest = manifest
	scan.ExecutionFingerprint = fingerprint
	scan.FingerprintScheme = scheme
	return nil
}

func normalizeExecutionIdentity(scannerID string, manifest *api.ScanExecutionManifest, fingerprint, scheme string) (*api.ScanExecutionManifest, string, string, error) {
	if scheme = strings.TrimSpace(scheme); scheme == "" {
		scheme = api.ScanFingerprintScheme
	}
	if manifest == nil {
		manifest = &api.ScanExecutionManifest{
			SchemaVersion: "v1", ScannerID: strings.TrimSpace(scannerID), FingerprintScheme: scheme,
		}
	}
	if fingerprint = strings.TrimSpace(fingerprint); fingerprint == "" {
		raw, err := literaljson.Marshal(manifest)
		if err != nil {
			return nil, "", "", err
		}
		sum := sha256.Sum256(raw)
		fingerprint = hex.EncodeToString(sum[:])
	}
	return manifest, fingerprint, scheme, nil
}

type reuseIdentity struct {
	WorkerSource         *WorkerSource      `json:"worker_source,omitempty"`
	BaseSnapshotID       string             `json:"base_snapshot_id"`
	Categories           []api.ScanCategory `json:"categories"`
	TargetKind           api.ScanTargetKind `json:"target_kind"`
	TargetPaths          []string           `json:"target_paths"`
	DeletedPaths         []string           `json:"deleted_paths"`
	ExecutionFingerprint string             `json:"execution_fingerprint"`
	FingerprintScheme    string             `json:"fingerprint_scheme"`
}

func scanReuseKey(scan api.CodeScan, baseSnapshotID string, worker *WorkerSource) (string, error) {
	categories := scan.Categories
	// Categories select a scanner but do not distinguish its evidence.
	if strings.TrimSpace(scan.ScannerID) != "" {
		categories = nil
	}
	raw, err := literaljson.Marshal(reuseIdentity{
		WorkerSource:         worker,
		BaseSnapshotID:       baseSnapshotID,
		Categories:           categories,
		TargetKind:           scan.TargetKind,
		TargetPaths:          NormalizeScanPaths(scan.TargetPaths),
		DeletedPaths:         NormalizeScanPaths(scan.DeletedPaths),
		ExecutionFingerprint: strings.TrimSpace(scan.ExecutionFingerprint),
		FingerprintScheme:    strings.TrimSpace(scan.FingerprintScheme),
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (s *RunStore) ensureAssessmentForScan(ctx context.Context, scan api.CodeScan) error {
	identity, err := s.tx.queries.GetSecurityAssessmentIdentity(ctx, scan.AssessmentID)
	if err == nil {
		if identity.CanonicalPath == scan.CanonicalPath &&
			identity.SourceSnapshotID == scan.SourceSnapshotID &&
			identity.TargetKind == string(scan.TargetKind) {
			return nil
		}
		// Secondary roots of a multi-root project pass carry their own
		// canonical path and source snapshot while sharing the pass's
		// assessment_id and target kind. Both root membership and snapshot
		// consistency must match the pass's frozen membership.
		if identity.CanonicalPath != scan.CanonicalPath && identity.TargetKind == string(scan.TargetKind) {
			matches, err := s.matchesMultiRootPassMember(ctx, scan)
			if err != nil || matches {
				return err
			}
		}
		return fmt.Errorf("security assessment %s does not match scan", scan.AssessmentID)
	}
	if !db.IsNoRows(err) {
		return err
	}
	_, err = s.EnsureAssessment(ctx, AssessmentDraft{
		ID: scan.AssessmentID, CanonicalPath: scan.CanonicalPath,
		SourceSnapshotID: scan.SourceSnapshotID, RequiredScanners: []string{scan.ScannerID},
		Target:  TargetSelection{Kind: scan.TargetKind, Paths: scan.TargetPaths, DeletedPaths: scan.DeletedPaths},
		Trigger: scan.Trigger, CreatedAt: scan.CreatedAt,
	})
	return err
}

func (s *RunStore) matchesMultiRootPassMember(ctx context.Context, scan api.CodeScan) (bool, error) {
	passID := strings.TrimSpace(scan.AssessmentID)
	canonical := strings.TrimSpace(scan.CanonicalPath)
	snapshotID := strings.TrimSpace(scan.SourceSnapshotID)
	if s == nil || s.tx.db == nil || passID == "" || canonical == "" || snapshotID == "" {
		return false, nil
	}
	validated, err := frozenRoots(ctx, s.tx.queries, passID)
	if err != nil || len(validated) <= 1 {
		return false, err
	}
	// Verify authoritative membership and dispatch-bound snapshot directly from
	// the pass's frozen required_roots_json rather than mutable scan_series rows.
	for _, r := range validated {
		if r.CanonicalPath == canonical {
			return r.SnapshotID != "" && r.SnapshotID == snapshotID, nil
		}
	}
	return false, nil
}

func insertRunFactsTx(ctx context.Context, tx *sql.Tx, scan api.CodeScan, baseSnapshotID string, workerSource *WorkerSource) error {
	manifestJSON, err := literaljson.Marshal(scan.ExecutionManifest)
	if err != nil {
		return err
	}
	pathsJSON, err := literaljson.Marshal(scan.TargetPaths)
	if err != nil {
		return err
	}
	deletedJSON, err := literaljson.Marshal(scan.DeletedPaths)
	if err != nil {
		return err
	}
	var worker string
	if workerSource != nil {
		raw, err := literaljson.Marshal(workerSource)
		if err != nil {
			return err
		}
		worker = string(raw)
	}
	return db.New(tx).InsertScanRunFacts(ctx, db.InsertScanRunFactsParams{
		WorkerSourceJson: worker,
		ScanID:           scan.ID, AssessmentID: scan.AssessmentID, BaseSnapshotID: baseSnapshotID,
		TargetKind: string(scan.TargetKind), TargetPathsJson: string(pathsJSON),
		DeletedPathsJson: string(deletedJSON), ExecutionManifestJson: string(manifestJSON),
		ExecutionFingerprint: scan.ExecutionFingerprint, FingerprintScheme: scan.FingerprintScheme,
		SourceCaptureQuality: scan.SourceCaptureQuality, SourceAdmissionMode: scan.SourceAdmissionMode,
		CoverageStatus: string(scan.CoverageStatus), FailureCode: scan.FailureCode,
		FindingSetID: scan.FindingSetID,
	})
}

func hydrateScanFacts(ctx context.Context, q *db.Queries, scan *api.CodeScan) (*WorkerSource, error) {
	if scan == nil || q == nil {
		return nil, nil
	}
	facts, err := q.GetScanRunFacts(ctx, scan.ID)
	if err != nil {
		if db.IsNoRows(err) {
			return nil, damaged(scan.ID, "record", err)
		}
		return nil, fmt.Errorf("scan %s authority facts: %w", scan.ID, err)
	}
	scan.AssessmentID = facts.AssessmentID
	scan.ExecutionFingerprint = facts.ExecutionFingerprint
	scan.FingerprintScheme = facts.FingerprintScheme
	scan.SourceCaptureQuality = facts.SourceCaptureQuality
	scan.SourceAdmissionMode = facts.SourceAdmissionMode
	scan.FailureCode = facts.FailureCode
	scan.FindingSetID = facts.FindingSetID
	scan.TargetKind = api.ScanTargetKind(facts.TargetKind)
	scan.CoverageStatus = api.ScanCoverageStatus(facts.CoverageStatus)
	var worker *WorkerSource
	unread := decodeParts(scan.ID, factParts(&facts, scan, &worker))
	if scan.ExecutionManifest == nil {
		scan.ExecutionManifest = &api.ScanExecutionManifest{}
	}
	return worker, unread
}

func storedScanFromRow(ctx context.Context, q *db.Queries, row db.CodeScans, includeFindings bool) (*api.CodeScan, error) {
	scan, err := listedScanFromRow(ctx, q, row, includeFindings)
	if err != nil {
		return nil, err
	}
	return scan, nil
}

// listedScanFromRow returns a scan whose result and facts are sound also beside
// the error that names what is damaged in its state.
func listedScanFromRow(ctx context.Context, q *db.Queries, row db.CodeScans, includeFindings bool) (*api.CodeScan, error) {
	scan, unread := scanStateFromRow(row)
	if scan.Status == api.CodeScanStatusComplete {
		if err := decodeScanResult(row, scan); err != nil {
			return nil, err
		}
	}
	scan, err := hydrateStoredScan(ctx, q, scan, includeFindings)
	if err != nil {
		return nil, err
	}
	return scan, unread
}

// hydrateStoredScan is the single place that populates a stored scan's current
// state, facts, prune status, and finding counts (plus full findings when
// includeFindings is true and findings are still retained). Callers pass the
// queries bound to their active read snapshot so nothing opens a second
// connection.
func hydrateStoredScan(ctx context.Context, q *db.Queries, scan *api.CodeScan, includeFindings bool) (*api.CodeScan, error) {
	if scan == nil {
		return nil, nil
	}
	pruned, err := q.GetHistoryBodyPrunedAt(ctx, db.GetHistoryBodyPrunedAtParams{Class: "scan_detail", OwnerID: scan.ID})
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	scan.DetailPrunedAt = pruned
	if _, err := hydrateScanFacts(ctx, q, scan); err != nil {
		return nil, err
	}
	if pruned != "" {
		scan.Findings = nil
		raw, sErr := q.GetScanSummary(ctx, scan.ID)
		if sErr != nil && !db.IsNoRows(sErr) {
			return nil, sErr
		}
		if sErr == nil && raw != "" {
			var summary api.CodeScan
			if uErr := json.Unmarshal([]byte(raw), &summary); uErr != nil {
				return nil, uErr
			}
			scan.FindingsCount = summary.FindingsCount
			scan.FindingsStored = summary.FindingsStored
			scan.FindingsMerged = summary.FindingsMerged
			scan.FindingsByLevel = summary.FindingsByLevel
		}
		return scan, nil
	}
	if scan.FindingSetID == "" {
		return scan, nil
	}
	if includeFindings {
		findings, coverage, err := findingSetForScan(ctx, q, scan.ID)
		if err != nil {
			return nil, err
		}
		if err := attachFindingHistory(ctx, q, scan.CanonicalPath, scan.ScannerID, findings); err != nil {
			return nil, err
		}
		scan.Findings = findings
		scan.FindingsStored = new(len(findings))
		scan.FindingsByLevel = scanfindings.CountFindingsByLevel(findings)
		scan.CoverageStatus = coverage
		return scan, nil
	}
	rollup, ok, err := loadFindingRollup(ctx, q, scan.FindingSetID)
	if err != nil {
		return nil, err
	}
	if !ok {
		entries, err := loadFindingEntries(ctx, q, scan.FindingSetID)
		if err != nil {
			return nil, err
		}
		rollup = rollupFindings(entries)
	}
	scan.Findings = nil
	scan.FindingsStored = new(rollup.Count)
	scan.FindingsByLevel = rollup.ByLevel
	return scan, nil
}

// EstablishesAuthority reports whether a scan completed with generation coverage.
func EstablishesAuthority(scan api.CodeScan) bool {
	return scan.Status == api.CodeScanStatusComplete && scan.CoverageStatus.IsEstablishesAbsence()
}

// FinalizeCompleteJSON atomically commits completion and its finding set, and
// leaves in claimed what was committed.
func (s *RunStore) FinalizeCompleteJSON(ctx context.Context, claimed *api.CodeScan, resultJSON []byte, findings []api.SecurityFinding, warnings []api.ScanWarning, coverage api.ScanCoverageStatus) (bool, error) {
	if claimed == nil || claimed.ID == "" || claimed.ClaimToken == "" {
		return false, fmt.Errorf("scan claim token required")
	}
	var result scanoutput.Result
	if err := json.Unmarshal(resultJSON, &result); err != nil {
		return false, fmt.Errorf("decode scan result: %w", err)
	}
	var (
		setID         string
		reduced       []api.SecurityFinding
		finalCoverage api.ScanCoverageStatus
	)
	won := false
	completedAt := time.Now().UTC()
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		changed, err := qtx.MarkScanComplete(ctx, db.MarkScanCompleteParams{
			ResultJson:  db.NullString(string(resultJSON)),
			CompletedAt: db.NullString(timelayout.Format(completedAt)),
			ID:          claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
		})
		if err != nil {
			return err
		}
		if changed != 1 {
			return nil
		}
		setID, reduced, finalCoverage, err = commitFindingSetTx(ctx, tx, claimed, findings, warnings, coverage)
		if err != nil {
			return err
		}
		worker, err := workerSourceTx(ctx, qtx, claimed.ID)
		if err != nil {
			return err
		}
		if worker == nil {
			if err := search.ProjectCompletedScanTx(ctx, tx, claimed, findings, completedAt); err != nil {
				return err
			}
		}
		won = true
		return s.tx.settleScanTx(ctx, tx, claimed.ID)
	})
	if err != nil || !won {
		return false, err
	}
	claimed.Status = api.CodeScanStatusComplete
	claimed.CompletedAt = &completedAt
	claimed.FindingSetID = setID
	claimed.Findings = reduced
	claimed.FindingsStored = new(len(reduced))
	claimed.FindingsCount = result.FindingsCount
	claimed.Warnings = warnings
	claimed.CoverageStatus = finalCoverage
	return true, nil
}

// recordNoResult is the one way to record that a scan ended without a result. It
// takes the reason, so that every such end also stands in the log, and drops the
// state that nobody can read, so that everybody can read how the scan ended.
func recordNoResult(ctx context.Context, q *db.Queries, scanID string, status api.CodeScanStatus, code, reason string) error {
	level := slog.LevelInfo
	if status == api.CodeScanStatusFailed || status == api.CodeScanStatusTimedOut {
		level = slog.LevelWarn
	}
	if err := dropDamagedState(ctx, q, scanID); err != nil {
		return err
	}
	err := q.SetScanRunFailure(ctx, db.SetScanRunFailureParams{
		CoverageStatus: string(api.ScanCoverageUnavailable), FailureCode: code, ScanID: scanID,
	})
	slog.Log(ctx, level, "scan ended without a result", "scan_id", scanID, "status", status, "code", code, "reason", reason, "error", err)
	return err
}

// FinalizeFailure atomically commits failure and unavailable coverage.
func (s *RunStore) FinalizeFailure(ctx context.Context, claimed *api.CodeScan, status api.CodeScanStatus, code, message string) (bool, error) {
	if claimed == nil || claimed.ID == "" || claimed.ClaimToken == "" {
		return false, fmt.Errorf("scan claim token required")
	}
	switch status {
	case api.CodeScanStatusFailed, api.CodeScanStatusTimedOut, api.CodeScanStatusCanceled:
	default:
		return false, fmt.Errorf("invalid scan failure status %q", status)
	}
	won := false
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		changed, err := qtx.MarkScanTerminalFailure(ctx, db.MarkScanTerminalFailureParams{
			Status: string(status), Error: db.NullString(strings.TrimSpace(message)),
			CompletedAt: db.NullString(timelayout.Format(time.Now().UTC())),
			ID:          claimed.ID, ClaimToken: db.NullString(claimed.ClaimToken),
		})
		if err != nil {
			return err
		}
		if changed != 1 {
			return nil
		}
		if err := recordNoResult(ctx, qtx, claimed.ID, status, strings.TrimSpace(code), message); err != nil {
			return err
		}
		won = true
		return s.tx.settleScanTx(ctx, tx, claimed.ID)
	})
	return won && err == nil, err
}

// PendingFailureCommit records the exact terminal fields committed by
// FinalizePendingFailure so callers falling back after a reread error publish
// the same values that were persisted.
type PendingFailureCommit struct {
	Won            bool
	Status         api.CodeScanStatus
	FailureCode    string
	Error          string
	CoverageStatus api.ScanCoverageStatus
	CompletedAt    time.Time
}

// FinalizePendingFailure records a typed failure before a job is claimed.
func (s *RunStore) FinalizePendingFailure(ctx context.Context, id, code, message string) (PendingFailureCommit, error) {
	return s.endPending(ctx, id, api.CodeScanStatusFailed, code, message)
}

func (s *RunStore) endPending(ctx context.Context, id string, status api.CodeScanStatus, code, message string) (PendingFailureCommit, error) {
	id = strings.TrimSpace(id)
	code = strings.TrimSpace(code)
	if id == "" || code == "" {
		return PendingFailureCommit{}, fmt.Errorf("scan id and failure code required")
	}
	trimmedMessage := strings.TrimSpace(message)
	var committed PendingFailureCommit
	err := s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		completedAt := time.Now().UTC()
		formatted := timelayout.Format(completedAt)
		if parsed, parseErr := time.Parse(timelayout.Layout, formatted); parseErr == nil {
			completedAt = parsed
		}
		changed, err := qtx.EndPendingScan(ctx, db.EndPendingScanParams{
			Status: string(status), Error: db.NullString(trimmedMessage),
			CompletedAt: db.NullString(formatted), ID: id,
		})
		if err != nil || changed != 1 {
			return err
		}
		if err := recordNoResult(ctx, qtx, id, status, code, trimmedMessage); err != nil {
			return err
		}
		committed = PendingFailureCommit{
			Won:            true,
			Status:         status,
			FailureCode:    code,
			Error:          trimmedMessage,
			CoverageStatus: api.ScanCoverageUnavailable,
			CompletedAt:    completedAt,
		}
		return s.tx.settleScanTx(ctx, tx, id)
	})
	if err != nil {
		return PendingFailureCommit{}, err
	}
	return committed, nil
}

func commitFindingSetTx(ctx context.Context, tx *sql.Tx, scan *api.CodeScan, findings []api.SecurityFinding, warnings []api.ScanWarning, coverage api.ScanCoverageStatus) (string, []api.SecurityFinding, api.ScanCoverageStatus, error) {
	qtx := db.New(tx)
	setID := uuid.NewString()
	findings = append([]api.SecurityFinding(nil), findings...)
	warnings = append([]api.ScanWarning(nil), warnings...)
	baseID := ""
	worker, err := workerSourceTx(ctx, qtx, scan.ID)
	if err != nil {
		return "", nil, coverage, err
	}
	if scan.TargetKind == api.ScanTargetPaths && worker == nil {
		base, baseErr := qtx.LatestCoveringFindingSetBase(ctx, db.LatestCoveringFindingSetBaseParams{
			ScanID:        scan.ID,
			CanonicalPath: scan.CanonicalPath, ScannerID: scan.ScannerID,
			ExecutionFingerprint: scan.ExecutionFingerprint,
			FingerprintScheme:    scan.FingerprintScheme,
		})
		err = baseErr
		switch {
		case err == nil:
			baseID = base
			baseFindings, err := loadFindingEntries(ctx, qtx, base)
			if err != nil {
				return "", nil, coverage, err
			}
			findings = reduceIncrementalFindings(baseFindings, findings, scan.TargetPaths, scan.DeletedPaths)
		case db.IsNoRows(err):
			baseID = ""
			coverage = api.ScanCoveragePartial
		default:
			return "", nil, coverage, err
		}
	}
	if worker == nil {
		if findings, err = withUnread(ctx, qtx, scan, findings); err != nil {
			return "", nil, coverage, err
		}
	}
	SortFindingsByIdentity(findings)
	warningsJSON, err := literaljson.Marshal(warnings)
	if err != nil {
		return "", nil, coverage, err
	}
	if err := qtx.InsertScanFindingSet(ctx, db.InsertScanFindingSetParams{
		ID: setID, ScanID: scan.ID, BaseSetID: db.NullString(baseID),
		CanonicalPath: scan.CanonicalPath, ScannerID: scan.ScannerID,
		SourceSnapshotID:     scan.SourceSnapshotID,
		ExecutionFingerprint: scan.ExecutionFingerprint,
		FingerprintScheme:    scan.FingerprintScheme, CoverageStatus: string(coverage),
		WarningsJson: string(warningsJSON),
		CreatedAt:    timelayout.Format(time.Now().UTC()),
	}); err != nil {
		return "", nil, coverage, err
	}
	for ordinal, finding := range findings {
		raw, err := literaljson.Marshal(finding)
		if err != nil {
			return "", nil, coverage, err
		}
		if err := qtx.InsertFindingEntry(ctx, db.InsertFindingEntryParams{FindingSetID: setID, Ordinal: int64(ordinal), FindingJson: string(raw)}); err != nil {
			return "", nil, coverage, err
		}
	}
	rollupJSON, err := literaljson.Marshal(rollupFindings(findings))
	if err != nil {
		return "", nil, coverage, err
	}
	if err := qtx.PutFindingRollup(ctx, db.PutFindingRollupParams{FindingSetID: setID, RollupJson: string(rollupJSON)}); err != nil {
		return "", nil, coverage, err
	}
	changed, err := qtx.BindScanFindingSet(ctx, db.BindScanFindingSetParams{
		FindingSetID: setID, CoverageStatus: string(coverage), ScanID: scan.ID,
	})
	if err != nil {
		return "", nil, coverage, err
	}
	if changed != 1 {
		return "", nil, coverage, fmt.Errorf("scan %s has no durable run facts", scan.ID)
	}
	return setID, findings, coverage, nil
}

func reduceIncrementalFindings(base, changed []api.SecurityFinding, targetPaths, deletedPaths []string) []api.SecurityFinding {
	replaced := append(NormalizeScanPaths(targetPaths), NormalizeScanPaths(deletedPaths)...)
	out := make([]api.SecurityFinding, 0, len(base)+len(changed))
	var shared []api.SecurityFinding
	for _, finding := range base {
		switch {
		case !FindingTouchesPaths(finding, replaced):
			out = append(out, finding)
		case slices.ContainsFunc(FindingFiles(finding), func(file string) bool { return !pathWithin(file, replaced) }):
			// It may live on in a file that this scan did not look at.
			shared = append(shared, finding)
		}
	}
	if len(shared) > 0 {
		changed = scanfindings.MergeByAdvisory(append(shared, changed...))
	}
	return append(out, changed...)
}

// FindingFiles names every file the finding's locations point at.
func FindingFiles(finding api.SecurityFinding) []string {
	var files []string
	scanfindings.VisitFindingLocations(&finding, func(location *api.SecurityFindingLocation) {
		files = append(files, strings.Trim(filepath.ToSlash(location.URI), "/"))
	})
	slices.Sort(files)
	return slices.Compact(files)
}

func FindingTouchesPaths(finding api.SecurityFinding, paths []string) bool {
	for _, location := range finding.Locations {
		if pathWithin(strings.Trim(filepath.ToSlash(location.URI), "/"), paths) {
			return true
		}
	}
	return false
}

// pathWithin reports whether the file is one of the paths or lies below one.
func pathWithin(file string, paths []string) bool {
	return slices.ContainsFunc(paths, func(raw string) bool {
		path := strings.Trim(filepath.ToSlash(raw), "/")
		return file == path || strings.HasPrefix(file, path+"/")
	})
}

func findingSetForScan(ctx context.Context, q *db.Queries, scanID string) ([]api.SecurityFinding, api.ScanCoverageStatus, error) {
	row, err := q.GetScanFindingSetForScan(ctx, scanID)
	if err != nil {
		return nil, "", fmt.Errorf("scan %s finding set: %w", scanID, err)
	}
	findings, err := loadFindingEntries(ctx, q, row.ID)
	if err != nil {
		return nil, "", err
	}
	return findings, api.ScanCoverageStatus(row.CoverageStatus), nil
}

func UniqueSortedStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
