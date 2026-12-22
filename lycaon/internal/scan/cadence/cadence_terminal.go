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

// recordPassRootProof persists the durable per-root proof for each bound
// recipient when all scanners for that root reach a terminal state. If
// persistence fails transiently, the pass is queued for durable reconciliation.
func (p seriesPlanner) recordPassRootProof(ctx context.Context, scan api.CodeScan) {
	if err := p.c.recordProofsForPassPath(ctx, scan.AssessmentID, scan.CanonicalPath, scan.SessionID, false); err != nil {
		slog.WarnContext(ctx, "record pass root proof; queued for reconciliation",
			"pass_id", scan.AssessmentID, "path", scan.CanonicalPath, "error", err)
		if p.c.pendingProofPasses == nil {
			p.c.pendingProofPasses = make(map[string]bool)
		}
		p.c.pendingProofPasses[scan.AssessmentID] = true
	}
}

// ReconcilePassRootProofs durably recomputes and persists any missing per-root
// recipient proofs for passID from authoritative durable scan and binding rows.
// Existing proofs are never overwritten so tampered/withheld proofs stay intact.
func (c *Service) ReconcilePassRootProofs(ctx context.Context, passID string) error {
	if c == nil || c.fullPasses == nil || strings.TrimSpace(passID) == "" {
		return nil
	}
	passScans, err := c.fullPasses.PassScans(ctx, passID)
	if err != nil {
		return err
	}
	paths := make(map[string]bool)
	for _, sc := range passScans {
		if sc.CanonicalPath != "" {
			paths[sc.CanonicalPath] = true
		}
	}
	var firstErr error
	for cp := range paths {
		if err := c.recordProofsForPassPath(ctx, passID, cp, "", true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *Service) reconcilePendingProofs(ctx context.Context) {
	c.mu.Lock()
	if len(c.pendingProofPasses) == 0 {
		c.mu.Unlock()
		return
	}
	pending := make([]string, 0, len(c.pendingProofPasses))
	for id := range c.pendingProofPasses {
		pending = append(pending, id)
	}
	c.mu.Unlock()

	for _, passID := range pending {
		if err := c.ReconcilePassRootProofs(ctx, passID); err == nil {
			c.mu.Lock()
			delete(c.pendingProofPasses, passID)
			c.mu.Unlock()
		}
	}
}

func (c *Service) resolveRootForFrozenPass(ctx context.Context, canonicalPath string, frozen []scanbase.RequiredRoot) (scanbase.RequiredRoot, bool) {
	if len(frozen) == 0 {
		if c.RootIdentity != nil {
			return c.RootIdentity(ctx, "", canonicalPath)
		}
		return scanbase.RequiredRoot{}, false
	}
	frozenByID := make(map[string]scanbase.RequiredRoot, len(frozen))
	for _, r := range frozen {
		frozenByID[r.RootID] = r
	}
	if c.RootIdentities != nil {
		var matched []scanbase.RequiredRoot
		for _, cand := range c.RootIdentities(ctx, canonicalPath) {
			if fr, ok := frozenByID[cand.RootID]; ok {
				matched = append(matched, fr)
			}
		}
		if len(matched) == 1 {
			return matched[0], true
		}
		return scanbase.RequiredRoot{}, false
	}
	if c.RootIdentity != nil {
		if cand, ok := c.RootIdentity(ctx, "", canonicalPath); ok {
			if fr, exists := frozenByID[cand.RootID]; exists {
				return fr, true
			}
		}
	}
	return scanbase.RequiredRoot{}, false
}

func (c *Service) recordProofsForPassPath(ctx context.Context, passID, canonicalPath, fallbackSessionID string, missingOnly bool) error {
	frozenRoots, hasFrozen, err := c.fullPasses.RequiredRootsForPass(ctx, passID)
	if err != nil {
		return err
	}
	root, ok := c.resolveRootForFrozenPass(ctx, canonicalPath, frozenRoots)
	if !ok || root.RootID == "" {
		if hasFrozen {
			return nil
		}
		return nil
	}
	passScans, err := c.fullPasses.PassScans(ctx, passID)
	if err != nil {
		return err
	}
	var rootScans []api.CodeScan
	allTerminal := true
	allComplete := true
	for _, sc := range passScans {
		if sc.CanonicalPath != canonicalPath {
			continue
		}
		rootScans = append(rootScans, sc)
		switch sc.Status {
		case api.CodeScanStatusComplete:
			if sc.CoverageStatus != api.ScanCoverageComplete {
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
		return nil
	}
	resultDigest := scanbase.ComputePassRootResultDigest(passID, rootScans)
	invRev, err := scanfindings.InventoryRevision(rootScans)
	if err != nil {
		return err
	}
	boundSessions, err := c.fullPasses.SessionIDsForPass(ctx, passID)
	if err != nil {
		return err
	}
	if sid := strings.TrimSpace(fallbackSessionID); sid != "" {
		seen := false
		for _, existing := range boundSessions {
			if existing == sid {
				seen = true
				break
			}
		}
		if !seen {
			boundSessions = append(boundSessions, sid)
		}
	}
	existingByAudience := map[string]bool{}
	if missingOnly {
		existingProofs, lErr := c.fullPasses.ListPassRootProofs(ctx, passID)
		if lErr != nil {
			return lErr
		}
		for _, ep := range existingProofs {
			if ep.RootID == root.RootID {
				existingByAudience[ep.Audience] = true
			}
		}
	}
	var firstErr error
	persistProof := func(audience string, visible bool) {
		if audience == "" {
			return
		}
		if missingOnly && existingByAudience[audience] {
			return
		}
		withheld := !visible
		scopeComplete := allComplete && visible
		proof := scanbase.PassProof{
			Operation:         "scan_totals_for_pass",
			ResultDigest:      resultDigest,
			Audience:          audience,
			PassID:            passID,
			RootID:            root.RootID,
			RootIncarnation:   root.Incarnation,
			InventoryRevision: invRev,
			ScopeComplete:     scopeComplete,
			Withheld:          withheld,
			IsSubtotal:        !scopeComplete || withheld,
		}
		proof.Digest = scanbase.ComputeProofDigest(proof)
		row := scanbase.PassRootProof{
			PassID:            passID,
			RootID:            root.RootID,
			Incarnation:       root.Incarnation,
			Operation:         proof.Operation,
			ResultDigest:      proof.ResultDigest,
			InventoryRevision: proof.InventoryRevision,
			Audience:          proof.Audience,
			Complete:          scopeComplete,
			Withheld:          withheld,
			ProofDigest:       proof.Digest,
		}
		if c.ProofPersistHook != nil {
			if hookErr := c.ProofPersistHook(ctx, row); hookErr != nil {
				if firstErr == nil {
					firstErr = hookErr
				}
				return
			}
		}
		if err := c.fullPasses.RecordPassRootProof(ctx, row); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	// Persist host-level completion independently of any recipient binding so
	// scanadmin, cadence, and merge passes settle cleanly without a session.
	persistProof(scanbase.PassCompletionAudience, true)
	for _, sid := range boundSessions {
		audience := ""
		if c.ProofAudience != nil {
			audience = c.ProofAudience(ctx, sid, passID)
		} else {
			audience = scanbase.BoundAudience(sid, "workflow")
		}
		visible := c.RootVisible == nil || c.RootVisible(ctx, sid, root.RootID)
		persistProof(audience, visible)
	}
	return firstErr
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
