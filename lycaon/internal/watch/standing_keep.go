package watch

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

const keepRequestKey = "standing:keep_request"

// Fingerprint the reviewed request before resolving defaults or converting relative times.
func keepRequestDigest(actor string, revision int, in StandingWatchInput) (string, error) {
	data, err := json.Marshal(struct {
		Actor    string
		Revision int
		Request  StandingWatchInput
	}{actor, revision, in})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func (e *StandingEngine) replayKeep(ctx context.Context, q db.DBTX, reg Registration, digest string) (StandingWatch, CancelReceipt, error) {
	ended := &KeepUnavailableError{Handle: reg.Handle, Reason: "watch has already ended"}
	if reg.Lifecycle.Outcome != OutcomeKept || reg.Cursors[keepRequestKey] != digest {
		return StandingWatch{}, CancelReceipt{}, ended
	}
	receipt, _, _, err := LoadFinalReceipt(ctx, q, reg.WatchID)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if receipt == nil || receipt.Outcome != OutcomeKept || receipt.StandingWatchID == "" {
		return StandingWatch{}, CancelReceipt{}, ended
	}
	sw, err := getStandingWatch(ctx, q, reg.Owner.ProjectID, receipt.StandingWatchID, e.store.clock.Now())
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if err := filterFinalReceipt(ctx, e.store, reg, receipt); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	return sw, *receipt, nil
}

func (e *StandingEngine) prepareKeepInput(ctx context.Context, actorPersonID string, agentReg Registration, in *StandingWatchInput, baseRevision int, now time.Time) (string, standingAction, error) {
	if in.ClearGate && in.Gate != nil {
		return "", "", invalidField("clear_gate", "cannot both set and clear the gate")
	}
	zone, err := keepTimeZone(agentReg.Conditions, in.TimeZone)
	if err != nil {
		return "", "", err
	}
	var replacesID string
	if draft := agentReg.Standing; draft != nil {
		replacesID = strings.TrimSpace(draft.Replaces)
		if in.Name == "" {
			in.Name = draft.Name
		}
		if in.Prompt == "" {
			in.Prompt = draft.Prompt
		}
	}
	action := replaceWatch
	if in.Enable != nil && *in.Enable {
		if replacesID == "" {
			return "", "", &ValidationError{Code: policycode.WatchConditionInvalid, Field: "enable", Message: "enable requires a disabled replacement"}
		}
		action = takeWatch
	}
	if replacesID != "" {
		basis, err := e.reviewedWatch(ctx, e.store.db, actorPersonID, in.ProjectID, replacesID, baseRevision, action)
		if err != nil {
			return "", "", err
		}
		if in.Gate == nil && !in.ClearGate && basis.Gate != nil {
			if err := verifyStandingRoots(ctx, e.store.db, in.ProjectID, basis.Authority, nil, basis.Gate); err != nil {
				return "", "", err
			}
		}
		inheritKeepSettings(in, basis)
	}
	if in.TimeZone == "" {
		in.TimeZone = zone
	}
	_, _, defTZ := lookupProjectDefaults(ctx, e, nil)
	if err := prepareKeepConditions(in, agentReg, now, defTZ); err != nil {
		return "", "", err
	}
	return replacesID, action, nil
}

// Apply replacement settings from the same revision reviewed again under the writer lock.
func inheritKeepSettings(in *StandingWatchInput, basis StandingWatch) {
	if in.Gate == nil && !in.ClearGate {
		in.Gate = basis.Gate
	}
	if in.MinGapMinutes == nil {
		in.MinGapMinutes = &basis.MinGapMinutes
	}
	if in.Target == nil {
		in.Target = &basis.Target
	}
	if in.Target.Kind != api.StandingWatchTargetKindExistingChat {
		if in.WorkflowID == "" {
			in.WorkflowID = basis.WorkflowID
		}
		if in.ModelID == nil {
			in.ModelID = &basis.ModelID
		}
	}
	if in.RunSpendLimitUSD == nil {
		in.RunSpendLimitUSD = &basis.RunSpendLimitUSD
	}
	if in.AllowUnpriced == nil {
		in.AllowUnpriced = &basis.AllowUnpriced
	}
	if in.DailyRunCap == nil {
		in.DailyRunCap = &basis.DailyRunCap
	}
	if in.TimeZone == "" {
		in.TimeZone = basis.TimeZone
	}
}

func keepTimeZone(conditions []awaitstore.Condition, reviewed string) (string, error) {
	if reviewed = strings.TrimSpace(reviewed); reviewed != "" {
		return reviewed, nil
	}
	var zone string
	for _, c := range conditions {
		if c.Kind != "timer" || c.TimeZone == "" {
			continue
		}
		if zone != "" && zone != c.TimeZone {
			return "", invalidField("time_zone", "choose one time zone for the proposal's timers")
		}
		zone = c.TimeZone
	}
	return zone, nil
}

func prepareKeepConditions(in *StandingWatchInput, reg Registration, now time.Time, defaultZone string) error {
	anchor := reg.CreatedAt
	if parsed, err := time.Parse(time.RFC3339Nano, reg.Cursors[timerAnchorCursorKey]); err == nil {
		anchor = parsed.UTC()
	}
	if in.TimeZone == "" {
		in.TimeZone = defaultZone
	}
	src := in.Conditions
	if src == nil {
		src = reg.Conditions
	}
	out := make([]awaitstore.Condition, len(src))
	for i, c := range src {
		if in.Conditions == nil {
			c.IncludeOwn = false
		}
		if c.Kind == "timer" {
			if c.DelayMS != 0 && (c.DelayMS < 0 || c.EveryMinutes != 0 || c.At != "" || c.Calendar != nil || c.DelayMS > int64((1<<63-1)/time.Millisecond)) {
				return invalidField(fmt.Sprintf("conditions[%d].delay_ms", i), "a positive delay cannot be combined with another timer mode")
			}
			c.TimeZone = in.TimeZone
		}
		out[i] = ConvertAgentTimerForStanding(c, reg.Lifecycle.Repeat, anchor, now, in.TimeZone)
	}
	in.Conditions = out
	return nil
}

func (e *StandingEngine) KeepAgentWatch(ctx context.Context, actorPersonID, sessionID, handle string, in StandingWatchInput, baseRevision int) (StandingWatch, CancelReceipt, error) {
	if e == nil || !e.store.Configured() {
		return StandingWatch{}, CancelReceipt{}, fmt.Errorf("watch store is not configured")
	}
	actorPersonID, sessionID, handle = strings.TrimSpace(actorPersonID), strings.TrimSpace(sessionID), strings.TrimSpace(handle)
	if actorPersonID == "" {
		return StandingWatch{}, CancelReceipt{}, &ValidationError{Code: policycode.WatchConditionInvalid, Field: "owner_person_id", Message: "person owner is required"}
	}
	agentReg, err := loadAgentWatchForKeep(ctx, e.store, sessionID, handle)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	now := e.store.clock.Now()
	if in.ProjectID != "" && in.ProjectID != agentReg.Owner.ProjectID {
		return StandingWatch{}, CancelReceipt{}, &UnknownHandleError{Handle: handle}
	}
	if err := requireActor(ctx, e.store.db, agentReg.Owner.ProjectID, actorPersonID, ""); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	in.ProjectID = agentReg.Owner.ProjectID
	digest, err := keepRequestDigest(actorPersonID, baseRevision, in)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if agentReg.Lifecycle.State != StateLive {
		return e.replayKeep(ctx, e.store.db, agentReg, digest)
	}
	if expiredAgent(agentReg, now) {
		if err := expireWatch(ctx, e.store, agentReg.WatchID, now); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
		return StandingWatch{}, CancelReceipt{}, &KeepUnavailableError{Handle: handle, Reason: "watch expired"}
	}
	if allowed, _, checkErr := checkWatchAuthority(e.store, ctx, agentReg); checkErr != nil {
		return StandingWatch{}, CancelReceipt{}, checkErr
	} else if !allowed {
		return StandingWatch{}, CancelReceipt{}, &KeepUnavailableError{Handle: handle, Reason: "source access has changed"}
	}
	if len(in.Conditions) == 0 {
		if err := verifyStandingRoots(ctx, e.store.db, agentReg.Owner.ProjectID, agentReg.Authority, agentReg.Conditions, nil); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
	}
	replacesID, action, err := e.prepareKeepInput(ctx, actorPersonID, agentReg, &in, baseRevision, now)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	prepared, err := normalizeStandingInput(ctx, e, in, now)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	cursors := map[string]string{standingLastEvalCursorKey: now.UTC().Format(time.RFC3339Nano)}
	initialManifests, gateBaselineJSON, err := initStandingBaselines(ctx, e, actorPersonID, prepared, cursors)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}

	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	liveAgent, err := loadRegistrationByIDTx(ctx, tx, agentReg.WatchID)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	now = e.store.clock.Now()
	if err := requireActor(ctx, tx, prepared.ProjectID, actorPersonID, ""); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if liveAgent.Lifecycle.State != StateLive {
		return e.replayKeep(ctx, tx, liveAgent, digest)
	}
	stopped, err := SessionStoppedTx(ctx, tx, sessionID)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if expiredAgent(liveAgent, now) {
		if err := commitExpiry(ctx, e.store, tx, liveAgent, now); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
		return StandingWatch{}, CancelReceipt{}, &KeepUnavailableError{Handle: handle, Reason: "watch expired"}
	}
	if stopped || liveAgent.Lifecycle.Revision != agentReg.Lifecycle.Revision || liveAgent.Owner != agentReg.Owner {
		return StandingWatch{}, CancelReceipt{}, &KeepUnavailableError{Handle: handle, Reason: "watch changed or ended"}
	}
	if err := verifyStandingBindings(ctx, tx, prepared); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	allowed, _, err := checkWatchAuthority(e.store, ctx, liveAgent)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if !allowed {
		return StandingWatch{}, CancelReceipt{}, &KeepUnavailableError{Handle: handle, Reason: "watch has already ended"}
	}

	var standingID string
	standingRev := 1
	if replacesID != "" {
		basis, err := e.reviewedWatch(ctx, tx, actorPersonID, prepared.ProjectID, replacesID, baseRevision, action)
		if err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
		if err := cancelOutstandingTx(ctx, e, tx, basis, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
		standingID = replacesID
		if standingRev, err = applyReplacesKeepTx(ctx, tx, actorPersonID, prepared, basis, cursors, gateBaselineJSON, now); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
	} else {
		keptFrom := &StandingKeptFrom{SessionID: sessionID, Handle: handle}
		if standingID, err = insertStandingWatchTx(ctx, tx, actorPersonID, prepared, cursors, gateBaselineJSON, keptFrom, now); err != nil {
			return StandingWatch{}, CancelReceipt{}, err
		}
	}

	finalReceipt, woke, err := finalizeKeptAgentWatchTx(ctx, e.store, tx, liveAgent, standingID, digest, now)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}

	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", liveAgent.Owner.ProjectID, liveAgent.Owner.SessionID, liveAgent.WatchID, "", liveAgent.Lifecycle.Revision+1); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}

	if err := publishWatchEventTx(ctx, e, tx, "watch.updated", prepared.ProjectID, "", standingID, "", standingRev); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if err := reserveSampledAlternatives(ctx, tx, prepared.Conditions); err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return StandingWatch{}, CancelReceipt{}, db.UniqueConflict(err)
	}
	retireWatchRuntime(e.store, liveAgent.WatchID)
	if replacesID != "" {
		e.notifyRunCapacity(prepared.ProjectID)
		retireWatchRuntime(e.store, replacesID)
	}
	if action == takeWatch {
		emitStandingNotice(ctx, e, prepared.ProjectID, replacesID, prepared.Name, NoticeStandingWatchDisabled, "", true)
	}
	for _, w := range woke {
		e.store.heap.Remove(KindWaitDeadline, w.lease.ID)
		notifyLeaseWake(e.store, ctx, w.lease, w.winner)
	}
	for altIdx, snap := range initialManifests {
		e.store.manifests.set(standingID, altIdx, snap)
	}
	sw, err := e.Get(ctx, prepared.ProjectID, standingID)
	if err != nil {
		return StandingWatch{}, CancelReceipt{}, err
	}
	armStandingWatchRuntime(e, sw, now)
	return sw, finalReceipt, nil
}

func loadAgentWatchForKeep(ctx context.Context, s *Store, sessionID, handle string) (Registration, error) {
	reg, err := scanRegistration(s.db.QueryRowContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND handle = ?`,
		sessionID, handle))
	if errors.Is(err, sql.ErrNoRows) {
		return Registration{}, &UnknownHandleError{Handle: handle}
	}
	if err != nil {
		return Registration{}, err
	}
	if reg.Owner.Kind == OwnerJob {
		return Registration{}, &KeepUnavailableError{Handle: handle, Reason: "worker watches belong to the worker job"}
	}
	if reg.Owner.Kind == OwnerPerson {
		return Registration{}, &KeepUnavailableError{Handle: handle, Reason: "watch has already ended"}
	}
	for _, c := range reg.Conditions {
		if !conditionStandingEligible(c.Kind) {
			return Registration{}, &KeepUnavailableError{Handle: handle, Reason: fmt.Sprintf("condition %s cannot be kept as a standing watch", c.Kind)}
		}
	}
	return reg, nil
}

func finalizeKeptAgentWatchTx(ctx context.Context, s *Store, tx *sql.Tx, liveAgent Registration, standingID, digest string, now time.Time) (CancelReceipt, []wokeLease, error) {
	finalReceipt, woke, err := cancelRegistrationTx(ctx, s, tx, liveAgent, OutcomeKept, now)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	finalReceipt.StandingWatchID = standingID
	rawFinal, err := json.Marshal(finalReceipt)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET final_receipt_json = ?, cursors_json=json_set(cursors_json, ?, ?) WHERE watch_id = ?`, string(rawFinal), "$."+keepRequestKey, digest, liveAgent.WatchID); err != nil {
		return CancelReceipt{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_deliveries SET payload_json = ? WHERE delivery_id = ?`, string(rawFinal), finalReceipt.ReceiptID); err != nil {
		return CancelReceipt{}, nil, err
	}
	if err := insertTerminalOutcomeMatchTx(ctx, tx, liveAgent.WatchID, MatchInput{
		SourceKind:   "standing_keep",
		OccurrenceID: "kept:" + standingID,
		Outcome:      awaitstore.Outcome(OutcomeKept),
		RetainedRef:  finalReceipt.ReceiptID,
		Evidence: map[string]any{
			"kind": "standing_keep", "outcome": string(OutcomeKept),
			"watch_id": standingID, "standing_watch_id": standingID,
		},
	}, now); err != nil {
		return CancelReceipt{}, nil, err
	}
	return finalReceipt, woke, nil
}
