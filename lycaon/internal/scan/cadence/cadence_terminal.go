package cadence

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// OnTerminal settles the series; its store notification wakes the cadence runner.
func (c *Service) OnTerminal(ctx context.Context, scan api.CodeScan) {
	if !configured(c) {
		return
	}
	if err := (seriesPlanner{c: c}).settleTerminal(ctx, scan); err != nil {
		slog.WarnContext(ctx, "settle scan series", "scan_id", scan.ID, "error", err)
	}
}

func (p seriesPlanner) settleTerminal(ctx context.Context, scan api.CodeScan) error {
	behind := scan.Status == api.CodeScanStatusComplete && p.scanGenerationBehind(ctx, scan)
	p.c.mu.Lock()
	defer p.c.mu.Unlock()
	return errors.Join(p.settleSeriesLocked(ctx, scan, behind), p.recordPassRootProofsLocked(ctx, scan))
}

func (p seriesPlanner) settleSeriesLocked(ctx context.Context, scan api.CodeScan, behind bool) error {
	row, err := p.c.series.SeriesByActiveScan(ctx, scan.ID)
	if err != nil || row == nil {
		return err
	}
	if scanbase.SelectedScanners(ctx, p.c.Registry, row.CanonicalPath).State(row.ScannerID) == scanbase.ScannerNotSelected {
		return p.retireLocked(ctx, *row)
	}
	completedAt := nowUTC(p.c)
	if scan.CompletedAt != nil {
		completedAt = scan.CompletedAt.UTC()
	}
	row.ActiveScanID = ""
	row.LastCompletedAt = completedAt

	switch scan.Status {
	case api.CodeScanStatusComplete:
		row.ConsecutiveFailures = 0
		row.ClearUnavailable()
		row.DispatchPaths = nil
		// The next delta starts at this generation regardless of scan coverage.
		row.LastCoveredSnapshotID = scan.SourceSnapshotID
		row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
		if scanbase.EstablishesAuthority(scan) {
			row.LastSuccessfulScanID = scan.ID
		}
		if behind && !row.WantsDispatch() {
			row.DesiredTrigger = api.ScanTriggerAuthorityRefresh
		}
	case api.CodeScanStatusFailed, api.CodeScanStatusTimedOut:
		if err := p.requeueOwedBaselineLocked(ctx, row, scan); err != nil {
			return err
		}
	case api.CodeScanStatusCanceled:
		switch {
		case row.DesiredPassID != "":
			// Stopped in favour of a waiting full pass: carry owed paths onto the pass.
			row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owedPathsForTerminal(row, scan))
			row.DispatchPaths = nil
		case scan.FailureCode == scanbase.FailureInterrupted:
			// Interrupted by host shutdown: keep owed work for the next start.
			if err := p.requeueOwedBaselineLocked(ctx, row, scan); err != nil {
				return err
			}
		default:
			// Stopped by a person: record this generation as baseline so the
			// canceled scan does not restart by itself.
			_, state, err := lookupBaselineSnapshot(ctx, p.c.Coordinator.SnapshotStore(), row.LastCoveredSnapshotID)
			switch state {
			case baselineUnknown:
				return err
			case baselineGone:
				if scan.SourceSnapshotID != "" {
					row.LastCoveredSnapshotID = scan.SourceSnapshotID
					row.LastCoveredExecutionFingerprint = scan.ExecutionFingerprint
				}
			case baselineThere:
			}
			row.DispatchPaths = nil
		}
	case api.CodeScanStatusSuperseded:
		if row.DesiredPassID != "" {
			row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owedPathsForTerminal(row, scan))
		}
		row.DispatchPaths = nil
	case api.CodeScanStatusPending, api.CodeScanStatusRunning:
	}
	return p.storeLocked(ctx, row)
}

// recordPassRootProofsLocked persists the scanned root's proofs for every pass
// the scan answers, including passes that reused it. Any proof that could not
// be stored remains owed in the database for reconciliation.
func (p seriesPlanner) recordPassRootProofsLocked(ctx context.Context, scan api.CodeScan) error {
	if p.c.fullPasses == nil {
		return nil
	}
	passIDs, err := p.c.fullPasses.PassIDsForScan(ctx, scan.ID)
	if err != nil {
		return err
	}
	for _, passID := range passIDs {
		fallbackSession := ""
		if passID == scan.AssessmentID {
			fallbackSession = scan.SessionID
		}
		if err := p.c.recordProofsForPassPath(ctx, passID, scan.CanonicalPath, fallbackSession, false); err != nil {
			slog.WarnContext(ctx, "record pass root proof; owed proof stays in store",
				"pass_id", passID, "path", scan.CanonicalPath, "error", err)
		}
	}
	return nil
}

// ReconcilePassRootProofs recomputes passID's per-root recipient proofs from
// durable scan and binding rows. It stores missing proofs and corrects
// incomplete ones; complete and withheld proofs stay as recorded.
func (c *Service) ReconcilePassRootProofs(ctx context.Context, passID string) error {
	if c == nil || c.fullPasses == nil || strings.TrimSpace(passID) == "" {
		return nil
	}
	bundle, err := c.fullPasses.PassWithScans(ctx, passID)
	if err != nil || bundle == nil {
		return err
	}
	paths := make(map[string]bool)
	for _, sc := range bundle.Scans {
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

func (c *Service) reconcileOwedProofs(ctx context.Context) {
	if c == nil || c.fullPasses == nil {
		return
	}
	owed, err := c.fullPasses.OwedPassProofs(ctx, "")
	if err != nil {
		slog.WarnContext(ctx, "list owed pass proofs", "error", err)
		return
	}
	type passFolder struct{ passID, canonicalPath string }
	seen := make(map[passFolder]bool, len(owed))
	for _, item := range owed {
		key := passFolder{passID: item.PassID, canonicalPath: item.CanonicalPath}
		if seen[key] {
			continue
		}
		seen[key] = true
		if err := c.recordProofsForPassPath(ctx, item.PassID, item.CanonicalPath, "", true); err != nil {
			slog.WarnContext(ctx, "reconcile owed pass proofs", "pass_id", item.PassID, "path", item.CanonicalPath, "error", err)
		}
	}
}

// recordProofsForPassPath stores one root's proof for the host and for each
// recipient once no scan of the root is running. With keepSettled, complete and
// withheld proofs already stored are kept.
func (c *Service) recordProofsForPassPath(ctx context.Context, passID, canonicalPath, fallbackSessionID string, keepSettled bool) error {
	bundle, err := c.fullPasses.PassWithScans(ctx, passID)
	if err != nil || bundle == nil || !bundle.Pass.HasFrozenRoots {
		return err
	}
	root, ok := scanbase.FrozenRootAt(bundle.Pass.RequiredRoots, canonicalPath)
	if !ok {
		return nil
	}
	if bundle.OwesOnPath(canonicalPath) {
		return nil
	}
	rootScans := slices.DeleteFunc(slices.Clone(bundle.Scans), func(s api.CodeScan) bool { return s.CanonicalPath != canonicalPath })
	answer, err := scanbase.AnswerRequiredRoot(passID, root, rootScans)
	if err != nil || answer.Running || len(rootScans) == 0 {
		return err
	}
	stored := map[string]scanbase.PassRootProof{}
	if keepSettled {
		proofs, err := c.fullPasses.ListPassRootProofs(ctx, passID)
		if err != nil {
			return err
		}
		for _, proof := range proofs {
			if proof.RootID == root.RootID {
				stored[proof.Audience] = proof
			}
		}
	}
	recipients, firstErr := c.proofRecipients(ctx, passID, root.RootID, fallbackSessionID)
	for _, recipient := range recipients {
		row := passRootProof(passID, root, answer, recipient)
		if prev, found := stored[recipient.audience]; found &&
			(prev.Complete || prev.Withheld || prev.ProofDigest == row.ProofDigest) {
			continue
		}
		if err := c.persistProof(ctx, row); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

type proofRecipient struct {
	audience string
	visible  bool
}

// proofRecipients starts with the host, so passes no session asked for settle too.
// With an error it still returns the recipients that could be read.
func (c *Service) proofRecipients(ctx context.Context, passID, rootID, fallbackSessionID string) ([]proofRecipient, error) {
	sessions, err := c.fullPasses.SessionIDsForPass(ctx, passID)
	if err != nil {
		return nil, err
	}
	if sid := strings.TrimSpace(fallbackSessionID); sid != "" && !slices.Contains(sessions, sid) {
		sessions = append(sessions, sid)
	}
	out := []proofRecipient{{audience: scanbase.PassCompletionAudience, visible: true}}
	var unread error
	for _, sid := range sessions {
		audience := scanbase.SessionProofAudience(sid)
		if audience == "" {
			continue
		}
		visible := false
		if c.RootVisible != nil {
			if visible, err = c.RootVisible(ctx, sid, rootID); err != nil {
				unread = errors.Join(unread, fmt.Errorf("read what session %s may see: %w", sid, err))
				continue
			}
		}
		out = append(out, proofRecipient{audience: audience, visible: visible})
	}
	return out, unread
}

func passRootProof(passID string, root scanbase.RequiredRoot, answer scanbase.PassRootAnswer, recipient proofRecipient) scanbase.PassRootProof {
	complete := answer.Complete && recipient.visible
	proof := scanbase.PassProof{
		Operation:         "scan_totals_for_pass",
		ResultDigest:      answer.ResultDigest,
		Audience:          recipient.audience,
		PassID:            passID,
		RootID:            root.RootID,
		RootIncarnation:   root.Incarnation,
		InventoryRevision: answer.InventoryRevision,
		ScopeComplete:     complete,
		Withheld:          !recipient.visible,
		IsSubtotal:        !complete,
	}
	return scanbase.PassRootProof{
		PassID:            passID,
		RootID:            root.RootID,
		Incarnation:       root.Incarnation,
		Operation:         proof.Operation,
		ResultDigest:      proof.ResultDigest,
		InventoryRevision: proof.InventoryRevision,
		Audience:          proof.Audience,
		Complete:          complete,
		Withheld:          proof.Withheld,
		ProofDigest:       scanbase.ComputeProofDigest(proof),
	}
}

func (c *Service) persistProof(ctx context.Context, row scanbase.PassRootProof) error {
	if c.ProofPersistHook != nil {
		if err := c.ProofPersistHook(ctx, row); err != nil {
			return err
		}
	}
	return c.fullPasses.RecordPassRootProof(ctx, row)
}

func (p seriesPlanner) requeueOwedBaselineLocked(ctx context.Context, row *scanbase.SeriesRow, scan api.CodeScan) error {
	owed := owedPathsForTerminal(row, scan)
	if row.DesiredPassID != "" {
		row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owed)
		row.DispatchPaths = nil
		return nil
	}
	_, state, err := lookupBaselineSnapshot(ctx, p.c.Coordinator.SnapshotStore(), row.LastCoveredSnapshotID)
	switch state {
	case baselineUnknown:
		return err
	case baselineThere:
		row.DispatchPaths = nil
		return nil
	case baselineGone:
	}
	row.DispatchPaths = nil
	if len(owed) == 0 {
		return nil
	}
	row.DesiredPaths = unionOwedPaths(row.DesiredPaths, owed)
	trigger := api.ScanTriggerWriteBurst
	if hasWholeTreePath(owed) {
		trigger = api.ScanTriggerAuthorityRefresh
	}
	row.DesiredTrigger = strongerTrigger(row.DesiredTrigger, trigger)
	armBackoff(row, cadenceCfg(p.c), nowUTC(p.c))
	return nil
}

func owedPathsForTerminal(row *scanbase.SeriesRow, scan api.CodeScan) []string {
	if hasWholeTreePath(row.DispatchPaths) {
		return []string{wholeTreeOwedPath}
	}
	if scan.TargetKind == api.ScanTargetPaths {
		if expanded := unionSorted(scan.TargetPaths, scan.DeletedPaths); len(expanded) > 0 {
			return expanded
		}
	}
	return row.DispatchPaths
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
