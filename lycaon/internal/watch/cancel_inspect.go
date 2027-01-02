package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/policycode"
)

// CancelReceipt is the single final receipt returned when a watch is canceled.
type CancelReceipt struct {
	ReceiptID         string           `json:"receipt_id"`
	WatchID           string           `json:"watch_id"`
	StandingWatchID   string           `json:"standing_watch_id,omitempty"`
	Handle            string           `json:"handle"`
	State             State            `json:"state"`
	Outcome           TerminalOutcome  `json:"outcome"`
	OmittedMatches    int              `json:"omitted_matches,omitempty"`
	OmittedMatchRefs  []string         `json:"omitted_match_refs,omitempty"`
	UnclaimedMatches  []RecordedMatch  `json:"unclaimed_matches,omitempty"`
	Overflow          *OverflowSummary `json:"overflow,omitempty"`
	PriorDeliveryRefs []string         `json:"prior_delivery_refs,omitempty"`
}

// InspectView describes a watch without acknowledging pending matches.
type InspectView struct {
	WatchID         string            `json:"watch_id"`
	Handle          string            `json:"handle"`
	State           State             `json:"state"`
	Outcome         TerminalOutcome   `json:"outcome,omitempty"`
	SourceStatus    string            `json:"source_status,omitempty"`
	Delivery        DeliveryMode      `json:"delivery"`
	Destination     string            `json:"destination"`
	ExpiresAt       string            `json:"expires_at"`
	PendingMatches  int               `json:"pending_matches"`
	LatestMatch     *RecordedMatch    `json:"latest_match,omitempty"`
	Overflow        *OverflowSummary  `json:"overflow,omitempty"`
	LastDeliveryRef string            `json:"last_delivery_ref,omitempty"`
	RetainedRefs    []string          `json:"retained_refs,omitempty"`
	DecisionStatus  map[string]string `json:"decision_status,omitempty"`
	// UncheckedConditions see nothing until their folder can be checked again.
	UncheckedConditions []string `json:"unchecked_conditions,omitempty"`
	FinalReceiptID      string   `json:"final_receipt_id,omitempty"`
	Revision            int      `json:"revision"`
}

// Cancel fences observations, frees capacity immediately and returns one idempotent final receipt.
func (s *Store) Cancel(ctx context.Context, owner Owner, handle string) (CancelReceipt, error) {
	if !s.Configured() {
		return CancelReceipt{}, fmt.Errorf("watch store is not configured")
	}
	now := s.clock.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CancelReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByHandleTx(ctx, tx, owner, handle)
	if err != nil {
		return CancelReceipt{}, err
	}
	prevFinalID := reg.Lifecycle.FinalReceiptID
	receipt, woke, err := cancelRegistrationTx(ctx, s, tx, reg, OutcomeCanceled, now)
	if err != nil {
		return CancelReceipt{}, err
	}
	if err := filterFinalReceipt(ctx, s, reg, &receipt); err != nil {
		return CancelReceipt{}, err
	}
	if prevFinalID == "" {
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
			return CancelReceipt{}, err
		}
	}
	stopped, err := isStoppedOrStopping(ctx, tx, s, reg.Owner.SessionID)
	if err != nil {
		return CancelReceipt{}, err
	}
	if err := tx.Commit(); err != nil {
		return CancelReceipt{}, err
	}
	if prevFinalID == "" {
		NotifyEvents(s)
	}
	retireWatchRuntime(s, reg.WatchID)
	if err := WithdrawAmbientWakeIfNoDemand(ctx, s, reg.Owner.SessionID); err != nil {
		slog.WarnContext(ctx, "withdraw ambient wake after watch cancel failed", "session_id", reg.Owner.SessionID, "error", err)
	}
	for _, w := range woke {
		s.heap.Remove(KindWaitDeadline, w.lease.ID)
		if !stopped {
			notifyLeaseWake(s, ctx, w.lease, w.winner)
		}
	}
	return receipt, nil
}

// Inspect reads watch state and latest evidence without acknowledging or consuming matches.
func (s *Store) Inspect(ctx context.Context, owner Owner, handle string) (InspectView, error) {
	if !s.Configured() {
		return InspectView{}, fmt.Errorf("watch store is not configured")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return InspectView{}, err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByHandleTx(ctx, tx, owner, handle)
	if err != nil {
		return InspectView{}, err
	}
	pendingCount, err := countPendingMatchesTx(ctx, tx, reg.WatchID)
	if err != nil {
		return InspectView{}, err
	}
	latest, refs, err := inspectMatchesSummaryTx(ctx, tx, reg.WatchID)
	if err != nil {
		return InspectView{}, err
	}
	lastDelivery, err := latestDeliveryForWatchTx(ctx, tx, reg.WatchID)
	if err != nil {
		return InspectView{}, err
	}
	may := matchAuthority(ctx, s, reg)
	allowed, unchecked, err := everyCondition(reg, may)
	if err != nil {
		return InspectView{}, err
	}
	if !allowed {
		// References and compacted matches can rest on any condition.
		refs, reg.Lifecycle.Overflow = nil, nil
		if latest != nil {
			reason, err := may(latest.SourceKind).withheld()
			if err != nil {
				return InspectView{}, err
			}
			if reason != "" {
				redacted := redactRecordedMatch(*latest, reg.WatchID, reason)
				latest = &redacted
			}
			if latest.RetainedRef != "" {
				refs = []string{latest.RetainedRef}
			}
		}
	}
	if !may("").allowed {
		reg.Cursors = nil
	}
	sourceStatus := ""
	if reg.Lifecycle.State.IsWatching() {
		sourceStatus = reg.Cursors[sourceStatusCursorKey]
	}
	return InspectView{
		WatchID:             reg.WatchID,
		Handle:              reg.Handle,
		State:               reg.Lifecycle.State,
		Outcome:             reg.Lifecycle.Outcome,
		SourceStatus:        sourceStatus,
		Delivery:            reg.Lifecycle.Delivery,
		Destination:         reg.Owner.Destination(),
		ExpiresAt:           reg.Lifecycle.ExpiresAt.UTC().Format(time.RFC3339),
		PendingMatches:      pendingCount,
		LatestMatch:         latest,
		Overflow:            reg.Lifecycle.Overflow,
		LastDeliveryRef:     lastDelivery,
		RetainedRefs:        refs,
		DecisionStatus:      extractDecisionStatusMap(reg.Cursors),
		UncheckedConditions: unchecked,
		FinalReceiptID:      reg.Lifecycle.FinalReceiptID,
		Revision:            reg.Lifecycle.Revision,
	}, nil
}

// SetDelivery updates a live watch's delivery mode.
func (s *Store) SetDelivery(ctx context.Context, owner Owner, handle string, mode DeliveryMode) (DeliveryMode, error) {
	if !s.Configured() {
		return "", fmt.Errorf("watch store is not configured")
	}
	owner = owner.Normalized()
	if mode != DeliveryCollect && mode != DeliveryWake {
		return "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: "delivery", Message: "delivery must be collect or wake"}
	}
	if owner.Kind == OwnerJob && mode == DeliveryWake {
		return "", &ValidationError{Code: policycode.WatchWakeNotAllowed, Field: "delivery", Message: "worker watches cannot request ambient wake"}
	}
	nowStr := s.clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByHandleTx(ctx, tx, owner, handle)
	if err != nil {
		return "", err
	}
	if reg.Lifecycle.State == StateTerminal {
		return "", &TerminalError{Handle: reg.Handle, Outcome: reg.Lifecycle.Outcome}
	}
	if mode == DeliveryWake {
		if reg.Cursors[standingDraftCursorKey] != "" {
			return "", &ValidationError{Code: policycode.WatchWakeNotAllowed, Field: "delivery", Message: "standing watch drafts cannot use ambient wake"}
		}
		if reg.Lifecycle.Repeat {
			for _, cond := range reg.Conditions {
				if cond.Kind == "timer" {
					return "", &ValidationError{Code: policycode.WatchWakeNotAllowed, Field: "delivery", Message: "repeating timer watches cannot request ambient wake"}
				}
			}
		}
	}
	if reg.Lifecycle.Delivery != mode {
		if err := releaseWatchReservationsTx(ctx, tx, reg); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_registrations SET delivery = ?, revision = revision + 1, updated_at = ? WHERE watch_id = ?`,
		string(mode), nowStr, reg.WatchID); err != nil {
		return "", err
	}
	if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	NotifyEvents(s)
	if mode == DeliveryCollect {
		if err := WithdrawAmbientWakeIfNoDemand(ctx, s, owner.SessionID); err != nil {
			slog.WarnContext(ctx, "withdraw ambient wake after delivery change failed", "session_id", owner.SessionID, "error", err)
		}
	} else if owner.Kind == OwnerSession && mode == DeliveryWake {
		s.OfferAmbientWake(owner.SessionID)
	}
	return mode, nil
}

// MarkSourceLost settles a live watch with outcome source_lost and wakes any selected wait.
func (s *Store) MarkSourceLost(ctx context.Context, watchID string) error {
	if !s.Configured() {
		return nil
	}
	now := s.clock.Now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByIDTx(ctx, tx, strings.TrimSpace(watchID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if reg.Owner.Kind == OwnerPerson || reg.Lifecycle.State != StateLive {
		return nil
	}
	if err := transitionTerminalTx(ctx, tx, reg, OutcomeSourceLost, now); err != nil {
		return err
	}
	if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
		return err
	}
	woke, err := settleSelectedLeasesForWatchTx(ctx, s, tx, reg.WatchID, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyEvents(s)
	retireWatchRuntime(s, reg.WatchID)
	for _, w := range woke {
		s.heap.Remove(KindWaitDeadline, w.lease.ID)
		notifyLeaseWake(s, ctx, w.lease, w.winner)
	}
	return nil
}

// Recover reconstructs the deadline heap and sampler from committed rows and settles overdue items.
func (s *Store) Recover(ctx context.Context) error {
	if !s.Configured() {
		return nil
	}
	return recoverStore(ctx, s)
}

func recoverStore(ctx context.Context, s *Store) error {
	s.heap.Reset()
	s.sampler = newSampler()
	s.manifests = newManifestStore()
	var unsettled []error
	for _, step := range []func(context.Context, *Store) error{
		recoverStoppedSessions, recoverRequests, recoverLiveWatches, recoverArmedLeases, recoverWakeRetries,
		func(ctx context.Context, s *Store) error {
			return recoverStandingWatches(ctx, s.Standing(), s.clock.Now())
		},
	} {
		err := step(ctx, s)
		unsettled = append(unsettled, err)
		if _, fault := bootrecovery.SplitItems(err); fault != nil {
			return errors.Join(unsettled...)
		}
	}
	// Deadline errors are reported and rearmed per key. Recovery of
	// unrelated waits must continue even when a gate is unavailable.
	if err := s.AdvanceDue(ctx); err != nil {
		unsettled = append(unsettled, ctx.Err())
	}
	return errors.Join(unsettled...)
}

// stoppedSessionsSQL lists the chats a stop has fenced. Recovery arms nothing
// of theirs, also when canceling their watches and waits failed.
const stoppedSessionsSQL = `SELECT session_id FROM watch_session_state WHERE stopped_at != ''`

func recoverStoppedSessions(ctx context.Context, s *Store) error {
	stoppedRows, err := s.db.QueryContext(ctx, stoppedSessionsSQL)
	if err != nil {
		return err
	}
	defer func() { _ = stoppedRows.Close() }()
	var stoppedIDs []string
	for stoppedRows.Next() {
		var id string
		if err := stoppedRows.Scan(&id); err != nil {
			return err
		}
		stoppedIDs = append(stoppedIDs, id)
	}
	if err := stoppedRows.Err(); err != nil {
		return err
	}
	_ = stoppedRows.Close()
	return bootrecovery.Each(ctx, "chat", stoppedIDs, bootrecovery.Self, func(ctx context.Context, id string) error {
		_, err := s.ReconcileStoppedSessions(ctx, id)
		return err
	})
}

func recoverLiveWatches(ctx context.Context, s *Store) error {
	now := s.clock.Now()
	liveRegs, err := queryRegistrations(ctx, s, s.db, `SELECT `+registrationColumns+` FROM watch_registrations WHERE (state='live' AND COALESCE(session_id, '') NOT IN (`+stoppedSessionsSQL+`)) OR (state='terminal' AND slot_released=0 AND cursors_json LIKE '%decision_status:%') ORDER BY seq ASC`)
	if err != nil {
		return err
	}
	for _, reg := range liveRegs {
		if reg.Lifecycle.State == StateTerminal {
			replayAfterSubscription(ctx, s, reg)
			continue
		}
		for altIdx, cond := range reg.Conditions {
			if cond.Kind == "file_change" {
				if snap, _ := decodePersistedManifest(reg.Cursors[fileManifestCursorKey(altIdx)]); snap != nil {
					s.manifests.set(reg.WatchID, altIdx, snap)
				}
			}
		}
		s.heap.Upsert(KindWatchExpiry, reg.WatchID, reg.Lifecycle.ExpiresAt)
		scheduleWatchTimer(s, reg)
		subscribeWatchSampler(s, reg, now)
		replayAfterSubscription(ctx, s, reg)
	}
	return nil
}

func recoverArmedLeases(ctx context.Context, s *Store) error {
	leaseRows, err := s.db.QueryContext(ctx, `SELECT wl.id, COALESCE(wl.deadline_at, ''), COALESCE(MIN(wws.expires_at), '')
		FROM wait_leases wl
		LEFT JOIN watch_wait_selections wws ON wws.lease_id = wl.id
		WHERE wl.status = 'armed' AND wl.session_id NOT IN (`+stoppedSessionsSQL+`)
		GROUP BY wl.id, wl.deadline_at`)
	if err != nil {
		return err
	}
	defer func() { _ = leaseRows.Close() }()
	for leaseRows.Next() {
		var leaseID, deadlineStr, minExpStr string
		if err := leaseRows.Scan(&leaseID, &deadlineStr, &minExpStr); err != nil {
			return err
		}
		var due time.Time
		if deadlineStr != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, deadlineStr); err == nil {
				due = parsed
			}
		}
		if minExpStr != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, minExpStr); err == nil && (due.IsZero() || parsed.Before(due)) {
				due = parsed
			}
		}
		if !due.IsZero() {
			s.heap.Upsert(KindWaitDeadline, leaseID, due)
		}
	}
	return leaseRows.Err()
}

func recoverWakeRetries(ctx context.Context, s *Store) error {
	retryRows, err := s.db.QueryContext(ctx, recoverWakeRetriesSQL)
	if err != nil {
		return err
	}
	defer func() { _ = retryRows.Close() }()
	for retryRows.Next() {
		var sessionID, retryStr string
		if err := retryRows.Scan(&sessionID, &retryStr); err != nil {
			return err
		}
		if retryAt, err := time.Parse(time.RFC3339Nano, retryStr); err == nil {
			s.heap.Upsert(KindWakeRetry, sessionID, retryAt)
		} else {
			s.OfferAmbientWake(sessionID)
		}
	}
	return retryRows.Err()
}
