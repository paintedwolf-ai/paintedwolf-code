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
	return p.c.series.UpsertSeries(ctx, *row)
}

// recordPassRootProofsLocked persists the scanned root's proofs for every pass
// the scan answers, including passes that reused it. Any proof that could not
// be stored remains owed in the database for reconciliation.
func (p seriesPlanner) recordPassRootProofsLocked(ctx context.Context, scan api.CodeScan) error {
	if p.c.fullPasses == nil {
		return nil
	}
	if p.c.PassIDsReadHook != nil {
		if err := p.c.PassIDsReadHook(ctx, scan.ID); err != nil {
			slog.WarnContext(ctx, "read passes for scan; owed proofs stay in store",
				"scan_id", scan.ID, "path", scan.CanonicalPath, "error", err)
			return err
		}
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
	frozenRoots, hasFrozen, err := c.fullPasses.RequiredRootsForPass(ctx, passID)
	if err != nil || !hasFrozen {
		return err
	}
	root, ok := scanbase.FrozenRootAt(frozenRoots, canonicalPath)
	if !ok {
		return nil
	}
	request, err := c.fullPasses.ReadFullPassRequest(ctx, passID)
	if err != nil {
		return err
	}
	passScans, err := c.fullPasses.PassScans(ctx, passID)
	if err != nil {
		return err
	}
	if c.series != nil {
		series, err := c.series.ListSeriesForPath(ctx, canonicalPath)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(series, func(row scanbase.SeriesRow) bool { return row.OwesPass(passID) }) {
			return nil
		}
	}
	rootScans := slices.DeleteFunc(passScans, func(s api.CodeScan) bool { return s.CanonicalPath != canonicalPath })
	answer, err := scanbase.AnswerPassRoot(passID, root.WantedScanners(request.Scanners), rootScans)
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
