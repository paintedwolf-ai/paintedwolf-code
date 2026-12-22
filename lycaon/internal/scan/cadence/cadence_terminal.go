package cadence

import (
	"context"
	"log/slog"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// OnTerminal settles the series; its store notification wakes the cadence runner.
func (c *Service) OnTerminal(ctx context.Context, scan api.CodeScan) {
	if !configured(c) {
		return
	}
	if err := (seriesPlanner{c: c}).settleTerminal(ctx, scan); err != nil {
		slog.WarnContext(ctx, "settle scan series", "scan_id", scan.ID, "error", err)
		return
	}
}

func (p seriesPlanner) settleTerminal(ctx context.Context, scan api.CodeScan) error {
	behind := scan.Status == api.CodeScanStatusComplete && p.scanGenerationBehind(ctx, scan)
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	row, err := p.c.series.SeriesByActiveScan(ctx, scan.ID)
	if err != nil || row == nil {
		return err
	}
	if selected, known := p.seriesSelected(ctx, *row); known && !selected {
		return p.c.series.DeleteSeries(ctx, row.CanonicalPath, row.ScannerID)
	} else if !known {
		slog.WarnContext(ctx, "scanner selection unreadable; keeping cadence series rather than deleting it",
			"component", "scan_cadence", "path", row.CanonicalPath, "scanner_id", row.ScannerID)
	}
	now := nowUTC(p.c)
	completedAt := now
	if scan.CompletedAt != nil {
		completedAt = scan.CompletedAt.UTC()
	}
	row.ActiveScanID = ""
	row.LastCompletedAt = completedAt
	row.UpdatedAt = now

	if scan.Status == api.CodeScanStatusComplete {
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		// The next delta starts at this generation regardless of scan coverage.
		row.LastCoveredSnapshotID = scan.SourceSnapshotID
		row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
		if scanbase.EstablishesAuthority(scan) {
			row.LastSuccessfulScanID = scan.ID
		}
		if behind && !row.WantsDispatch() {
			row.DesiredTrigger = api.ScanTriggerAuthorityRefresh
			p.arm(row, now, 0)
		}
	}
	if err := p.c.series.UpsertSeries(ctx, *row); err != nil {
		return err
	}
	if scan.AssessmentID != "" && p.c.fullPasses != nil {
		p.recordPassRootProof(ctx, scan)
	}
	return nil
}

// recordPassRootProof persists the durable per-root proof for a pass when all
// scanners for that root reach a terminal state.
func (p seriesPlanner) recordPassRootProof(ctx context.Context, scan api.CodeScan) {
	if p.c.RootIdentity == nil {
		return
	}
	root, ok := p.c.RootIdentity(ctx, scan.CanonicalPath)
	if !ok || root.RootID == "" {
		return
	}
	fullPass, err := p.c.fullPasses.FullPass(ctx, scan.AssessmentID)
	if err != nil || fullPass == nil {
		return
	}
	var rootScans []api.CodeScan
	allTerminal := len(fullPass.Members) > 0
	allComplete := allTerminal
	for _, m := range fullPass.Members {
		if m.Phase != api.FullPassMemberStarted || m.Scan == nil {
			allTerminal = false
			allComplete = false
			continue
		}
		if m.Scan.CanonicalPath != scan.CanonicalPath {
			continue
		}
		rootScans = append(rootScans, *m.Scan)
		switch m.Scan.Status {
		case api.CodeScanStatusComplete:
			if m.Scan.CoverageStatus != api.ScanCoverageComplete {
				allComplete = false
			}
		case api.CodeScanStatusPending, api.CodeScanStatusRunning:
			allTerminal = false
			allComplete = false
		default:
			allComplete = false
		}
	}
	if !allTerminal || len(rootScans) == 0 {
		return
	}
	resultDigest := scanbase.ComputePassRootResultDigest(scan.AssessmentID, rootScans)
	invRev, err := scanfindings.InventoryRevision(rootScans)
	if err != nil {
		invRev = ""
	}
	sessionID := strings.TrimSpace(scan.SessionID)
	if sessionID == "" {
		if boundSessions, sErr := p.c.fullPasses.SessionIDsForPass(ctx, scan.AssessmentID); sErr == nil && len(boundSessions) > 0 {
			sessionID = boundSessions[0]
		}
	}
	audience := ""
	if p.c.ProofAudience != nil {
		audience = p.c.ProofAudience(ctx, sessionID, scan.AssessmentID)
	} else if sessionID != "" {
		audience = scanbase.BoundAudience(sessionID, "workflow")
	}
	proof := scanbase.PassProof{
		Operation:         "scan_totals_for_pass",
		ResultDigest:      resultDigest,
		Audience:          audience,
		PassID:            scan.AssessmentID,
		RootID:            root.RootID,
		RootIncarnation:   root.Incarnation,
		InventoryRevision: invRev,
		ScopeComplete:     allComplete,
		Withheld:          false,
		IsSubtotal:        !allComplete,
	}
	proof.Digest = scanbase.ComputeProofDigest(proof)
	if err := p.c.fullPasses.RecordPassRootProof(ctx, scanbase.PassRootProof{
		PassID:            scan.AssessmentID,
		RootID:            root.RootID,
		Incarnation:       root.Incarnation,
		Operation:         proof.Operation,
		ResultDigest:      proof.ResultDigest,
		InventoryRevision: proof.InventoryRevision,
		Audience:          proof.Audience,
		Complete:          allComplete,
		Withheld:          false,
		ProofDigest:       proof.Digest,
	}); err != nil {
		slog.WarnContext(ctx, "record pass root proof", "pass_id", scan.AssessmentID, "root_id", root.RootID, "error", err)
	}
}

// An empty registry result can indicate a read failure; unknown selection preserves the series.
func (p seriesPlanner) seriesSelected(ctx context.Context, row scanbase.SeriesRow) (selected bool, known bool) {
	scanners := scanbase.ListSelectedScanners(ctx, p.c.Registry, row.CanonicalPath)
	if len(scanners) == 0 {
		return false, false
	}
	for _, scanner := range scanners {
		if scanner.ID == row.ScannerID {
			return true, true
		}
	}
	return false, true
}

func (p seriesPlanner) scanGenerationBehind(ctx context.Context, scan api.CodeScan) bool {
	store := p.c.Coordinator.SnapshotStore()
	if store == nil || scan.SourceSnapshotID == "" {
		return false
	}
	refresh, err := store.RefreshPending(ctx, scan.SourceSnapshotID)
	if err != nil {
		slog.WarnContext(ctx, "check scan generation coverage", "scan_id", scan.ID, "error", err)
		return true
	}
	return refresh
}

func (p seriesPlanner) reconcileActive(ctx context.Context) {
	rows, err := p.c.series.ListActiveSeries(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list active scan series", "error", err)
		return
	}
	for _, row := range rows {
		scan, getErr := p.c.reads.Get(ctx, row.ActiveScanID)
		if getErr != nil {
			slog.WarnContext(ctx, "read active scan series member", "scan_id", row.ActiveScanID, "error", getErr)
			continue
		}
		if scan != nil && scanbase.StatusTerminal(scan.Status) {
			p.c.OnTerminal(ctx, *scan)
		}
	}
}
