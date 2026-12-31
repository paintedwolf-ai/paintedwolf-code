package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// Register validates and stores a watch subscription, or replays an existing invocation receipt.
func (s *Store) Register(ctx context.Context, req RegisterRequest) (RegisterReceipt, error) {
	if !s.Configured() {
		return RegisterReceipt{}, fmt.Errorf("watch store is not configured")
	}
	if err := bindAgentSources(&req); err != nil {
		return RegisterReceipt{}, err
	}
	return s.registerBound(ctx, req)
}

func (s *Store) registerBound(ctx context.Context, req RegisterRequest) (RegisterReceipt, error) {
	now := s.clock.Now()
	normalized, err := normalizeRegisterRequest(req, now)
	if err != nil {
		return RegisterReceipt{}, err
	}
	if err := verifyAgentCapture(s, ctx, normalized); err != nil {
		return RegisterReceipt{}, err
	}
	if stopping, err := isTreeStopping(ctx, s, normalized.Owner.SessionID); err != nil {
		return RegisterReceipt{}, err
	} else if stopping {
		return RegisterReceipt{}, ErrSessionStopped
	}
	baseMatches, err := collectInitialProcessMatches(ctx, s, normalized)
	if err != nil {
		return RegisterReceipt{}, err
	}
	if normalized.Repeat || len(baseMatches) == 0 {
		outMatches, oErr := collectInitialProcessOutputMatches(ctx, s, &normalized)
		if oErr != nil {
			return RegisterReceipt{}, oErr
		}
		baseMatches = append(baseMatches, outMatches...)
	}
	initialManifests, gapMatch, sourceLostOnInit, bErr := initFileAndGitBaselines(ctx, s, &normalized)
	if bErr != nil {
		return RegisterReceipt{}, bErr
	}
	baseCursors := make(map[string]string, len(normalized.Cursors))
	for k, v := range normalized.Cursors {
		baseCursors[k] = v
	}

	var (
		receipt        RegisterReceipt
		reg            Registration
		replayed       bool
		initialMatches []MatchInput
	)
	for attempt := range maxWatchGenerationAttempts {
		normalized.Cursors = make(map[string]string, len(baseCursors))
		for k, v := range baseCursors {
			normalized.Cursors[k] = v
		}
		initialMatches = append([]MatchInput(nil), baseMatches...)
		var coordGuard *awaitstore.ParentGenerationGuard
		if normalized.Repeat || len(initialMatches) == 0 {
			coordMatches, coordCursors, guard, cErr := collectInitialCoordinatorMatches(ctx, s, normalized)
			if cErr != nil {
				return RegisterReceipt{}, cErr
			}
			coordGuard = guard
			for k, v := range coordCursors {
				normalized.Cursors[k] = v
			}
			initialMatches = append(initialMatches, coordMatches...)
		}
		if gapMatch != nil {
			initialMatches = append(initialMatches, *gapMatch)
		}
		if !normalized.Repeat && len(initialMatches) > 1 {
			initialMatches = initialMatches[:1]
		}

		var commitErr error
		receipt, reg, replayed, commitErr = commitRegisteredWatchTx(ctx, s, normalized, now, initialMatches, coordGuard, sourceLostOnInit)
		if errors.Is(commitErr, awaitstore.ErrGenerationMismatch) {
			if attempt+1 == maxWatchGenerationAttempts {
				return RegisterReceipt{}, commitErr
			}
			continue
		}
		if commitErr != nil {
			return RegisterReceipt{}, commitErr
		}
		break
	}
	if !replayed {
		NotifyEvents(s)
		for altIdx, snap := range initialManifests {
			s.manifests.set(reg.WatchID, altIdx, snap)
		}
		if reg.Lifecycle.State == StateLive {
			s.heap.Upsert(KindWatchExpiry, reg.WatchID, reg.Lifecycle.ExpiresAt)
			scheduleWatchTimer(s, reg)
			subscribeWatchSampler(s, reg, now)
		}
	}
	if !replayed && len(initialMatches) > 0 {
		receipt = reconcileInitialProcessClaims(s, ctx, reg, receipt, initialMatches)
		if receipt.PendingMatches > 0 && reg.Owner.Kind == OwnerSession && reg.Lifecycle.Delivery == DeliveryWake {
			s.OfferAmbientWake(reg.Owner.SessionID)
		}
	}
	if !replayed && !sourceLostOnInit && (reg.Lifecycle.State == StateLive || len(extractDecisionStatusMap(reg.Cursors)) > 0) && hasReplaySource(reg.Conditions) {
		replayAfterSubscription(ctx, s, reg)
		receipt, err = readRegistrationReceipt(ctx, s, reg.WatchID)
		if err != nil {
			return RegisterReceipt{}, err
		}
	}
	if receipt.StandingDraft {
		overlaps := s.Standing().Overlapping(ctx, normalized.Owner.ProjectID, normalized.Conditions)
		if overlaps == nil {
			overlaps = []OverlappingStandingWatch{}
		}
		receipt.OverlappingStanding = overlaps
	}
	return receipt, nil
}

func reconcileInitialProcessClaims(s *Store, ctx context.Context, reg Registration, receipt RegisterReceipt, initial []MatchInput) RegisterReceipt {
	for _, m := range initial {
		if m.SourceKind != ConditionProcessDone {
			continue
		}
		handle, _ := m.Evidence["handle"].(string)
		decision, err := ClaimPresentation(ctx, s, reg.Owner, m.OccurrenceID, ClaimWatchEvidence, false, "")
		if err != nil {
			continue
		}
		if decision.TransferredKick && handle != "" {
			notifyProcessKickTransfer(s, reg.Owner.SessionID, handle)
		}
		if handle != "" {
			notifyProcessObserve(s, reg.Owner.SessionID, handle)
		}
		if decision.AlreadyAdmitted && decision.ExistingReceiptID != "" {
			if _, err := s.db.ExecContext(ctx, `UPDATE watch_matches
				SET reservation_state = 'delivered', retained_ref = ?
				WHERE watch_id = ? AND source_occurrence_id = ? AND reservation_state = 'pending'`,
				decision.ExistingReceiptID, reg.WatchID, m.OccurrenceID); err != nil {
				slog.WarnContext(ctx, "mark initial watch match delivered", "watch_id", reg.WatchID, "err", err)
			}
			if _, err := s.db.ExecContext(ctx, releaseTerminalInitialWatchSlotSQL, reg.WatchID); err != nil {
				slog.WarnContext(ctx, "release terminal initial watch slot", "watch_id", reg.WatchID, "err", err)
			}
			if receipt.PendingMatches > 0 {
				receipt.PendingMatches--
			}
		}
	}
	return receipt
}

func normalizeRegisterRequest(req RegisterRequest, now time.Time) (RegisterRequest, error) {
	req.Owner = req.Owner.Normalized()
	if err := req.Owner.Validate(); err != nil {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "owner", Message: err.Error()}
	}
	req.InvocationID = strings.TrimSpace(req.InvocationID)
	req.DerivedCommandHandle = strings.TrimSpace(req.DerivedCommandHandle)
	if req.Owner.Kind == OwnerPerson || req.Owner.OwnerPersonID != "" {
		return RegisterRequest{}, invalidField("owner", "agent watches require a session or job")
	}
	if req.Owner.SessionID == "" || req.Owner.ProjectID == "" {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "owner", Message: "session and project are required"}
	}
	if req.Delivery == "" {
		req.Delivery = DeliveryCollect
	}
	if req.Delivery != DeliveryCollect && req.Delivery != DeliveryWake {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "delivery", Message: "delivery must be collect or wake"}
	}
	if req.Owner.Kind == OwnerJob && req.Delivery == DeliveryWake {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchWakeNotAllowed, Field: "delivery", Message: "worker watches cannot request ambient wake"}
	}
	if req.Standing != nil {
		if req.Delivery == DeliveryWake {
			return RegisterRequest{}, &ValidationError{Code: policycode.WatchDraftInvalid, Field: "delivery", Fields: []string{"standing", "delivery"}, Message: "standing watch drafts force delivery=collect and cannot use wake"}
		}
		req.Delivery = DeliveryCollect
	}
	if len(req.Conditions) < api.AgentWatchConditionsMinItems || len(req.Conditions) > api.AgentWatchConditionsMaxItems {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "conditions", Message: fmt.Sprintf("conditions must contain %d to %d items", api.AgentWatchConditionsMinItems, api.AgentWatchConditionsMaxItems)}
	}
	allTerminal := true
	hasTimer := false
	for i, cond := range req.Conditions {
		kind := strings.TrimSpace(cond.Kind)
		if kind == "" || kind == ConditionWatchMatch || kind == awaitstore.ConditionProgramDone {
			return RegisterRequest{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: fmt.Sprintf("conditions.%d.kind", i), Message: fmt.Sprintf("condition kind %q is not allowed on watch", kind)}
		}
		if kind == "timer" {
			hasTimer = true
		}
		if !isTerminalCondition(cond) {
			allTerminal = false
		}
	}
	if req.Repeat && allTerminal {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchRepeatUnsupported, Field: "repeat", Message: "all conditions are terminal one-shots and cannot repeat"}
	}
	if req.Repeat && hasTimer && req.Delivery == DeliveryWake {
		return RegisterRequest{}, &ValidationError{Code: policycode.WatchWakeNotAllowed, Field: "delivery", Message: "repeating timer watches cannot request ambient wake"}
	}
	if req.ExpiresAt.IsZero() {
		req.ExpiresAt = now.Add(DefaultLifetime)
	} else {
		req.ExpiresAt = req.ExpiresAt.UTC()
		ahead := req.ExpiresAt.Sub(now)
		if ahead < MinLifetime || ahead > MaxLifetime {
			return RegisterRequest{}, &ValidationError{Code: policycode.WatchExpiryInvalid, Field: "expires_at", Message: "expires_at must be between 1 minute and 30 days ahead"}
		}
	}
	if req.Cursors == nil {
		req.Cursors = map[string]string{}
	}
	if hasTimer && req.Cursors[timerAnchorCursorKey] == "" {
		req.Cursors[timerAnchorCursorKey] = now.UTC().Format(time.RFC3339Nano)
	}
	if req.Standing != nil {
		if raw, err := json.Marshal(req.Standing); err == nil {
			req.Cursors[standingDraftCursorKey] = string(raw)
		}
	}
	return req, nil
}

const standingDraftCursorKey = "_standing_draft"

// DismissedStandingDraftHandle returns the handle of a dismissed standing-watch draft
// in sessionID with identical normalized conditions, or "" when none matches.
func (s *Store) DismissedStandingDraftHandle(ctx context.Context, sessionID string, conditions []awaitstore.Condition) (string, error) {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || len(conditions) == 0 {
		return "", nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT handle, conditions_json FROM watch_registrations
		WHERE session_id = ? AND terminal_outcome = 'dismissed'
		  AND (standing_draft IS NOT NULL OR json_extract(cursors_json, '$._standing_draft') IS NOT NULL)
		ORDER BY seq DESC`,
		strings.TrimSpace(sessionID))
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var handle, condJSON string
		if err := rows.Scan(&handle, &condJSON); err != nil {
			return "", err
		}
		var stored []awaitstore.Condition
		if json.Unmarshal([]byte(condJSON), &stored) == nil && StandingConditionsEqual(stored, conditions) {
			return handle, nil
		}
	}
	return "", rows.Err()
}

func collectInitialProcessMatches(ctx context.Context, s *Store, req RegisterRequest) ([]MatchInput, error) {
	var out []MatchInput
	seen := map[string]bool{}
	for _, cond := range req.Conditions {
		if cond.Kind != ConditionProcessDone {
			continue
		}
		for _, handle := range cond.Handles {
			handle = strings.TrimSpace(handle)
			if handle == "" || seen[handle] {
				continue
			}
			seen[handle] = true
			fact, done, err := lookupProcess(s, ctx, req.Owner.SessionID, handle)
			if err != nil {
				return nil, err
			}
			if !done {
				continue
			}
			occ := fact.OccurrenceID
			if occ == "" {
				occ = "process_done:" + handle
			}
			if fact.Outcome == "" {
				return nil, fmt.Errorf("process completion for %s has no outcome", handle)
			}
			out = append(out, fact.matchInput(handle, occ))
			if !req.Repeat {
				return out, nil
			}
		}
	}
	return out, nil
}

func registerWatchTx(ctx context.Context, tx *sql.Tx, req RegisterRequest, now time.Time, initial []MatchInput, sourceLostOnInit bool) (RegisterReceipt, Registration, bool, error) {
	if req.InvocationID != "" {
		existing, found, err := findByInvocationTx(ctx, tx, req.Owner.SessionID, req.InvocationID)
		if err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
		if found {
			pending, err := countPendingMatchesTx(ctx, tx, existing.WatchID)
			if err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
			return buildRegisterReceipt(existing, pending), existing, true, nil
		}
	}
	if req.DerivedCommandHandle != "" {
		existing, found, err := findByDerivedCommandTx(ctx, tx, req.Owner, req.DerivedCommandHandle)
		if err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
		if found {
			pending, err := countPendingMatchesTx(ctx, tx, existing.WatchID)
			if err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
			return buildRegisterReceipt(existing, pending), existing, true, nil
		}
	} else {
		if err := enforceExplicitCapacityTx(ctx, tx, req.Owner); err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
	}

	seq, err := allocateWatchSeqTx(ctx, tx, req.Owner.SessionID)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	handle := watchHandle(seq)
	watchID := uuid.NewString()
	condBytes, err := json.Marshal(req.Conditions)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	authBytes, err := json.Marshal(req.Authority)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	cursorBytes, err := json.Marshal(req.Cursors)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	expStr := req.ExpiresAt.UTC().Format(time.RFC3339Nano)
	repeatInt := 0
	if req.Repeat {
		repeatInt = 1
	}

	var standingJSON string
	if req.Standing != nil {
		rawDraft, dErr := json.Marshal(req.Standing)
		if dErr != nil {
			return RegisterReceipt{}, Registration{}, false, dErr
		}
		standingJSON = string(rawDraft)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_registrations (
		watch_id, project_id, owner_kind, session_id, worker_job_id, handle, seq,
		derived_command_handle, creating_invocation_id, standing_draft, conditions_json, authority_json,
		cursors_json, delivery, repeat, expires_at, state, created_at, updated_at
	) VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, 'live', ?, ?)`,
		watchID, req.Owner.ProjectID, string(req.Owner.Kind), req.Owner.SessionID, req.Owner.WorkerJobID,
		handle, seq, req.DerivedCommandHandle, req.InvocationID, standingJSON, string(condBytes), string(authBytes),
		string(cursorBytes), string(req.Delivery), repeatInt, expStr, nowStr, nowStr,
	); err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}

	for _, match := range initial {
		alreadyAdmitted := false
		existingReceipt := ""
		if stands, err := decisionStandsTx(ctx, tx, match); err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		} else if !stands {
			continue
		}
		if match.ClaimPresentation {
			decision, err := claimPresentationTx(ctx, tx, now, req.Owner, match.OccurrenceID, ClaimWatchEvidence, false, "")
			if err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
			if decision.AlreadyAdmitted {
				alreadyAdmitted = true
				existingReceipt = decision.ExistingReceiptID
				match.RetainedRef = existingReceipt
			} else if !decision.Granted {
				continue
			}
		}
		recorded, inserted, err := insertMatchTx(ctx, tx, watchID, match, nil, now)
		if err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
		if inserted && alreadyAdmitted {
			if _, err := tx.ExecContext(ctx,
				`UPDATE watch_matches SET reservation_state = 'delivered', delivery_id = NULLIF(?, '') WHERE match_id = ?`,
				existingReceipt, recorded.MatchID); err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
		}
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	if sourceLostOnInit && reg.Owner.Kind != OwnerPerson {
		onlyLostSourceMatch := len(initial) == 1 && initial[0].Outcome == awaitstore.OutcomeCoverageExceeded
		if reg.Lifecycle.State == StateLive {
			if err := transitionTerminalTx(ctx, tx, reg, OutcomeSourceLost, now); err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
			reg, err = loadRegistrationByIDTx(ctx, tx, watchID)
			if err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
		} else if onlyLostSourceMatch && reg.Lifecycle.Outcome != OutcomeSourceLost {
			nowStr := now.UTC().Format(time.RFC3339Nano)
			if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
				SET terminal_outcome = ?, ended_at = COALESCE(ended_at, ?), revision = revision + 1, updated_at = ?
				WHERE watch_id = ?`,
				string(OutcomeSourceLost), nowStr, nowStr, reg.WatchID); err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
			reg, err = loadRegistrationByIDTx(ctx, tx, watchID)
			if err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
		}
	}
	pending, err := countPendingMatchesTx(ctx, tx, watchID)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	return buildRegisterReceipt(reg, pending), reg, false, nil
}

func buildRegisterReceipt(reg Registration, pending int) RegisterReceipt {
	state := "pending"
	if reg.Lifecycle.State == StateTerminal && reg.Lifecycle.Outcome == OutcomeSourceLost {
		state = string(StateTerminal)
	} else if pending > 0 || reg.Lifecycle.Outcome == OutcomeCompleted {
		state = "matched"
	}
	out := RegisterReceipt{
		WatchID:        reg.WatchID,
		Handle:         reg.Handle,
		State:          state,
		Delivery:       reg.Lifecycle.Delivery,
		Destination:    reg.Owner.Destination(),
		ExpiresAt:      reg.Lifecycle.ExpiresAt.UTC().Format(time.RFC3339),
		WaitCondition:  watchMatchCondition(reg.Handle),
		PendingMatches: pending,
		Hint:           "When you need this result, pass this condition to wait.",
	}
	if reg.Standing != nil || reg.Cursors[standingDraftCursorKey] != "" {
		out.StandingDraft = true
		out.OverlappingStanding = []OverlappingStandingWatch{}
	}
	return out
}

func findByInvocationTx(ctx context.Context, tx *sql.Tx, sessionID, invocationID string) (Registration, bool, error) {
	reg, err := scanRegistration(tx.QueryRowContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND creating_invocation_id = ?`,
		sessionID, invocationID))
	if errors.Is(err, sql.ErrNoRows) {
		return Registration{}, false, nil
	}
	return reg, err == nil, err
}

func findByDerivedCommandTx(ctx context.Context, tx *sql.Tx, owner Owner, cmdHandle string) (Registration, bool, error) {
	reg, err := scanRegistration(tx.QueryRowContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND COALESCE(worker_job_id, '') = ? AND derived_command_handle = ?`,
		owner.SessionID, owner.WorkerJobID, cmdHandle))
	if errors.Is(err, sql.ErrNoRows) {
		return Registration{}, false, nil
	}
	return reg, err == nil, err
}

func enforceExplicitCapacityTx(ctx context.Context, tx *sql.Tx, owner Owner) error {
	rows, err := tx.QueryContext(ctx, `SELECT handle, state, slot_released FROM watch_registrations
		WHERE session_id = ? AND owner_kind = ? AND COALESCE(worker_job_id, '') = ?
		  AND (derived_command_handle IS NULL OR derived_command_handle = '')
		  AND slot_released = 0
		ORDER BY seq ASC`,
		owner.SessionID, string(owner.Kind), owner.WorkerJobID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	liveCount := 0
	slotCount := 0
	var reclaimable []string
	for rows.Next() {
		var handle, state string
		var released int
		if err := rows.Scan(&handle, &state, &released); err != nil {
			return err
		}
		slotCount++
		if state == string(StateLive) {
			liveCount++
		}
		reclaimable = append(reclaimable, handle)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if liveCount >= MaxLiveExplicitWatches || slotCount >= MaxTotalExplicitSlots {
		return &CapacityError{
			LiveCount:          liveCount,
			SlotCount:          slotCount,
			ReclaimableHandles: reclaimable,
		}
	}
	return nil
}

// watchHandle is the session-scoped handle of the watch allocated seq.
func watchHandle(seq int) string {
	return fmt.Sprintf("watch-%d", seq)
}

// watchMatchCondition is the wait condition a registration receipt offers.
func watchMatchCondition(handle string) awaitstore.Condition {
	return awaitstore.Condition{Kind: ConditionWatchMatch, Handles: []string{handle}}
}

// ensureSessionStateTx gives the session its row before something is recorded in
// it. A session without one was never stopped and has no wakes counted.
func ensureSessionStateTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO watch_session_state (session_id, next_seq) VALUES (?, 1) ON CONFLICT(session_id) DO NOTHING`, sessionID)
	return err
}

func allocateWatchSeqTx(ctx context.Context, tx *sql.Tx, sessionID string) (int, error) {
	if err := ensureSessionStateTx(ctx, tx, sessionID); err != nil {
		return 0, err
	}
	var seq int
	if err := tx.QueryRowContext(ctx,
		`SELECT next_seq FROM watch_session_state WHERE session_id = ?`, sessionID).Scan(&seq); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_session_state SET next_seq = next_seq + 1 WHERE session_id = ?`, sessionID); err != nil {
		return 0, err
	}
	return seq, nil
}
