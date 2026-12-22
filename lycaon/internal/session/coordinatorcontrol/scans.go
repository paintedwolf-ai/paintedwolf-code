package coordinatorcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/pkg/api"
)

type ScanSessions interface {
	WorkspaceNotificationIDs(context.Context, string, string) ([]string, error)
}
type ScanEvidenceRuns interface {
	ActiveRunOwnsScanEvidence(context.Context, string) bool
}
type Scans struct {
	Sessions                ScanSessions
	Runtime                 *coordinator.Runtime
	Wait                    ScanWaitState
	Evidence                ScanEvidenceRuns
	Arbiter                 interface{ BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) }
	DurableAdmissionReceipt func(ctx context.Context, sessionID, scanID string) (receiptID string, admitted bool, err error)
	OnArbitrationError      func(ctx context.Context, sessionID, scanID string, err error)
	ScanLookup              func(ctx context.Context, scanID string) (*api.CodeScan, error)
	RecoverDeliver          func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error
	WatchSessions           func(ctx context.Context) ([]string, error)
	OnWatchScanFinished     func(ctx context.Context, sessionID string, scan api.CodeScan) bool

	mu           sync.Mutex
	inFlight     map[string]struct{}
	pendingRetry map[string]api.CodeScan
}

const scanDeltaNoteLimit = 8

type ScanWaitState struct {
	// InFlight reports whether a scan or full pass the session requested is unfinished.
	InFlight func(ctx context.Context, sessionID string) bool
	// Requested reports whether the session asked for the scan.
	Requested func(ctx context.Context, sessionID, scanID string) bool
}

func (m *Scans) Finished(ctx context.Context, scan api.CodeScan) {
	if err := m.FinishedErr(ctx, scan); err != nil && m != nil && strings.TrimSpace(scan.ID) != "" {
		m.mu.Lock()
		if m.pendingRetry == nil {
			m.pendingRetry = make(map[string]api.CodeScan)
		}
		m.pendingRetry[scan.ID] = scan
		m.mu.Unlock()
	}
}

// RetryPending replays scan completion wakes whose earlier arbitration or
// acknowledgment failed (for example during a transient storage failure).
func (m *Scans) RetryPending(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	if len(m.pendingRetry) == 0 {
		m.mu.Unlock()
		return nil
	}
	scans := make([]api.CodeScan, 0, len(m.pendingRetry))
	for _, s := range m.pendingRetry {
		scans = append(scans, s)
	}
	m.mu.Unlock()

	var errs []error
	for _, scan := range scans {
		if err := m.FinishedErr(ctx, scan); err != nil {
			errs = append(errs, err)
			continue
		}
		m.mu.Lock()
		delete(m.pendingRetry, scan.ID)
		m.mu.Unlock()
	}
	return errors.Join(errs...)
}

// PendingRetryCount returns the number of scan completions awaiting retry.
func (m *Scans) PendingRetryCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.pendingRetry)
}

// FinishedErr delivers scan completion wakes through the fenced presentation
// arbiter, failing closed on transaction or acknowledgment errors so callers
// can preserve the wake for retry without bypassing arbitration.
func (m *Scans) FinishedErr(ctx context.Context, scan api.CodeScan) error {
	if m == nil || m.Wait.Requested == nil {
		return nil
	}
	loop := m.Runtime.CoordinatorLoop()
	wokeWait := map[string]bool{}
	var errs []error
	for _, sessionID := range loop.Waits.SessionsSleepingOn(loopwake.WaitTriggerScanDone) {
		if !m.Wait.Requested(ctx, sessionID, scan.ID) {
			continue
		}
		proceed, claim, release, err := m.arbitrateScanPresentation(ctx, sessionID, scan.ID)
		if err != nil {
			errs = append(errs, err)
			if m.OnArbitrationError != nil {
				m.OnArbitrationError(ctx, sessionID, scan.ID, err)
			}
			continue
		}
		if !proceed {
			wokeWait[sessionID] = true
			continue
		}
		wokeWait[sessionID] = true
		env := scanFinishedEnvelope(scan)
		env.PresentationClaim = claim
		_ = loop.Nudges.NudgeScanFinishedTicket(ctx, sessionID, scan.ID, env)
		release()
	}
	if m.WatchSessions != nil && m.OnWatchScanFinished != nil {
		if ids, err := m.WatchSessions(ctx); err == nil {
			for _, sessionID := range ids {
				if wokeWait[sessionID] || !m.Wait.Requested(ctx, sessionID, scan.ID) {
					continue
				}
				m.OnWatchScanFinished(ctx, sessionID, scan)
			}
		}
	}
	return errors.Join(errs...)
}
func (m *Scans) arbitrateScanPresentation(ctx context.Context, sessionID, scanID string) (bool, *kick.PresentationClaim, func(), error) {
	noop := func() {}
	if m.Arbiter == nil {
		return true, nil, noop, nil
	}
	occ := questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:" + strings.TrimSpace(scanID)}
	occKey, err := occ.Key()
	if err != nil {
		return false, nil, noop, err
	}
	claimID := "scan_wait:" + strings.TrimSpace(scanID)
	claimant := questionledgers.Claimant{
		Kind:      questionledgers.ClaimantAmbient,
		ID:        claimID,
		ReceiptID: claimID,
	}
	if m.DurableAdmissionReceipt != nil {
		durableReceipt, admitted, err := m.DurableAdmissionReceipt(ctx, sessionID, scanID)
		if err != nil {
			return false, nil, noop, fmt.Errorf("check durable scan admission for %s: %w", scanID, err)
		}
		if admitted {
			tx, err := m.Arbiter.BeginTx(ctx, nil)
			if err != nil {
				return false, nil, noop, fmt.Errorf("begin durable scan admission tx for %s: %w", scanID, err)
			}
			defer func() { _ = tx.Rollback() }()
			if _, err := questionledgers.ConfirmDurableAdmissionTx(ctx, tx, occ, sessionID, claimant, durableReceipt); err != nil {
				return false, nil, noop, fmt.Errorf("confirm durable scan admission for %s: %w", scanID, err)
			}
			if err := tx.Commit(); err != nil {
				return false, nil, noop, fmt.Errorf("commit durable scan admission for %s: %w", scanID, err)
			}
			return false, nil, noop, nil
		}
	}
	flightKey := sessionID + "|" + occ.TaskID
	alreadyInFlight := false
	m.mu.Lock()
	if m.inFlight == nil {
		m.inFlight = make(map[string]struct{})
	}
	if _, ok := m.inFlight[flightKey]; ok {
		alreadyInFlight = true
	} else {
		m.inFlight[flightKey] = struct{}{}
	}
	m.mu.Unlock()
	releaseFlight := func() {
		if alreadyInFlight {
			return
		}
		m.mu.Lock()
		delete(m.inFlight, flightKey)
		m.mu.Unlock()
	}
	claimant.AllowRecovery = !alreadyInFlight

	tx, err := m.Arbiter.BeginTx(ctx, nil)
	if err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("begin scan presentation tx for %s: %w", scanID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, sessionID, claimant)
	if err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("arbitrate scan presentation for %s: %w", scanID, err)
	}
	if err := tx.Commit(); err != nil {
		releaseFlight()
		return false, nil, noop, fmt.Errorf("commit scan presentation for %s: %w", scanID, err)
	}
	if !res.Granted {
		releaseFlight()
		return false, nil, noop, nil
	}
	owner := res.Owner()
	claim := &kick.PresentationClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   occKey,
		ClaimantKind:    string(owner.Kind),
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}
	return true, claim, releaseFlight, nil
}

func scanFinishedEnvelope(scan api.CodeScan) anchor.Envelope {
	return anchor.Envelope{
		Subject:           scan.ID,
		ScanID:            scan.ID,
		ScanStatus:        string(scan.Status),
		ScanCategories:    scanCategoriesLabel(scan.Categories),
		ScanFindingsCount: scan.FindingsCount,
	}
}

// RecoverPresentation recovers an abandoned unadmitted scan_done reservation
// using the same ScanLookup and scanFinishedEnvelope path as first delivery.
// If authoritative scan facts are unavailable, it returns an error before
// mutating arbitration or committing any message so the claim stays recoverable.
func (m *Scans) RecoverPresentation(ctx context.Context, p questionledgers.PendingPresentation) (bool, error) {
	if m == nil || !strings.HasPrefix(p.OccurrenceKey, "task:scan_done:") {
		return false, nil
	}
	scanID := strings.TrimSpace(strings.TrimPrefix(p.OccurrenceKey, "task:scan_done:"))
	if scanID == "" {
		return true, fmt.Errorf("scan recovery: empty scan_id in %q", p.OccurrenceKey)
	}
	if m.ScanLookup == nil {
		return true, fmt.Errorf("scan recovery for %s: scan lookup unavailable", scanID)
	}
	scan, err := m.ScanLookup(ctx, scanID)
	if err != nil {
		return true, fmt.Errorf("scan recovery lookup for %s: %w", scanID, err)
	}
	if scan == nil {
		return true, fmt.Errorf("scan recovery lookup for %s: scan not found", scanID)
	}
	if m.Arbiter == nil || m.RecoverDeliver == nil {
		return true, fmt.Errorf("scan recovery for %s: arbiter or delivery owner unavailable", scanID)
	}
	tx, err := m.Arbiter.BeginTx(ctx, nil)
	if err != nil {
		return true, fmt.Errorf("begin scan recovery tx for %s: %w", scanID, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(
		ctx, tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: "scan_done:" + scanID},
		p.DestinationSessionID,
		questionledgers.Claimant{
			Kind:          p.ClaimantKind,
			ID:            p.ClaimantID,
			ReceiptID:     p.ReceiptID,
			AllowRecovery: true,
		},
	)
	if err != nil {
		return true, fmt.Errorf("arbitrate scan recovery for %s: %w", scanID, err)
	}
	if err := tx.Commit(); err != nil {
		return true, fmt.Errorf("commit scan recovery for %s: %w", scanID, err)
	}
	if !res.Granted {
		return true, nil
	}
	owner := res.Owner()
	env := scanFinishedEnvelope(*scan)
	env.PresentationClaim = &kick.PresentationClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   p.OccurrenceKey,
		ClaimantKind:    string(owner.Kind),
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}
	if err := m.RecoverDeliver(ctx, p.DestinationSessionID, anchor.ScanFinished, env); err != nil {
		return true, fmt.Errorf("deliver recovered scan %s: %w", scanID, err)
	}
	return true, nil
}

func scanCategoriesLabel(categories []api.ScanCategory) string {
	parts := make([]string, 0, len(categories))
	for _, c := range categories {
		if s := strings.TrimSpace(string(c)); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ", ")
}
func (m *Scans) Delta(ctx context.Context, scan api.CodeScan, introduced, fixed []api.SecurityFinding) {
	if m == nil || m.Sessions == nil || strings.TrimSpace(scan.CanonicalPath) == "" || (len(introduced) == 0 && len(fixed) == 0) {
		return
	}
	data := map[string]any{
		"scan_id":                  scan.ID,
		"scanner_id":               scan.ScannerID,
		"introduced_count":         len(introduced),
		"fixed_count":              len(fixed),
		"introduced":               scanDeltaNoteRows(introduced),
		"fixed":                    scanDeltaNoteRows(fixed),
		"introduced_omitted_count": max(0, len(introduced)-scanDeltaNoteLimit),
		"fixed_omitted_count":      max(0, len(fixed)-scanDeltaNoteLimit),
	}
	rt := m.Runtime
	var after string
	for {
		ids, err := m.Sessions.WorkspaceNotificationIDs(ctx, scan.CanonicalPath, after)
		if err != nil || len(ids) == 0 {
			return
		}
		for _, id := range ids {
			if m.Evidence != nil && m.Evidence.ActiveRunOwnsScanEvidence(ctx, id) {
				continue
			}
			rt.Anchors().Emit(ctx, id, anchor.ScanDelta, anchor.Envelope{ScanID: scan.ID, Vars: data})
		}
		after = ids[len(ids)-1]
	}
}
func scanDeltaNoteRows(findings []api.SecurityFinding) []map[string]any {
	rows := make([]map[string]any, 0, min(len(findings), scanDeltaNoteLimit))
	for i, finding := range findings {
		if i >= scanDeltaNoteLimit {
			break
		}
		row := map[string]any{"rule_id": finding.RuleID, "level": string(finding.Level), "message": finding.Message}
		if len(finding.Locations) > 0 {
			row["path"] = finding.Locations[0].URI
			row["line"] = finding.Locations[0].StartLine
		}
		rows = append(rows, row)
	}
	return rows
}
