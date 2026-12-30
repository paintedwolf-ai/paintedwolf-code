package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/runeclamp"
)

// MatchInput describes one producer observation to record against a watch.
type MatchInput struct {
	Alternative  int
	SourceKind   string
	OccurrenceID string
	Outcome      awaitstore.Outcome
	Evidence     map[string]any
	RetainedRef  string
	Restricted   bool
	// SourceLost ends the watch with this match, which says why.
	SourceLost            bool
	ClaimPresentation     bool
	ParentGenerationGuard *awaitstore.ParentGenerationGuard
}

// matchInput records full completion evidence on either side of watch
// registration. A previously admitted receipt instead carries a reference.
func (f ProcessCompletionFact) matchInput(handle, occurrence string) MatchInput {
	return MatchInput{
		SourceKind:   ConditionProcessDone,
		OccurrenceID: occurrence,
		Outcome:      f.Outcome,
		Evidence: map[string]any{
			"kind":    ConditionProcessDone,
			"handle":  handle,
			"outcome": string(f.Outcome),
			"code":    f.Code,
			"report":  f.Report,
		},
	}
}

// RecordedMatch is a persisted match row.
type RecordedMatch struct {
	MatchID            string          `json:"match_id"`
	WatchID            string          `json:"watch_id"`
	Handle             string          `json:"handle,omitempty"`
	Seq                int             `json:"seq"`
	SourceKind         string          `json:"source_kind"`
	OccurrenceID       string          `json:"occurrence_id"`
	Outcome            string          `json:"outcome"`
	Evidence           json.RawMessage `json:"evidence"`
	RetainedRef        string          `json:"retained_ref,omitempty"`
	Restricted         bool            `json:"restricted,omitempty"`
	ReceiptHandle      string          `json:"receipt_handle,omitempty"`
	SharedPresentation bool            `json:"shared_presentation,omitempty"`
}

// RecordMatch commits a match, advances optional cursors, compacts overflow and settles selected waits.
func (s *Store) RecordMatch(ctx context.Context, watchID string, input MatchInput, cursorUpdates map[string]string) (RecordedMatch, bool, error) {
	return recordObservation(ctx, s, watchID, input, cursorUpdates, nil)
}

type observationOutcome int

const (
	observationDeclined observationOutcome = iota
	observationRecorded
	observationAlreadyRecorded
)

func recordObservation(ctx context.Context, s *Store, watchID string, input MatchInput, cursorUpdates map[string]string, presentation *PresentationDecision) (RecordedMatch, bool, error) {
	recorded, outcome, err := recordObservationOutcome(ctx, s, watchID, input, cursorUpdates, presentation)
	return recorded, outcome == observationRecorded, err
}

func recordObservationOutcome(ctx context.Context, s *Store, watchID string, input MatchInput, cursorUpdates map[string]string, presentation *PresentationDecision) (RecordedMatch, observationOutcome, error) {
	if !s.Configured() {
		return RecordedMatch{}, observationDeclined, fmt.Errorf("watch store is not configured")
	}
	// Worktree validation can invoke git. Keep it outside the writer transaction.
	watchID = strings.TrimSpace(watchID)
	checked, err := loadRegistrationByIDTx(ctx, s.db, watchID)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	allowed, _, authorityErr := checkWatchAuthority(s, ctx, checked)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	defer func() { _ = tx.Rollback() }()

	preReg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	now := s.clock.Now()
	if expiredAgent(preReg, now) {
		return RecordedMatch{}, observationDeclined, commitExpiry(ctx, s, tx, preReg, now)
	}
	if (preReg.Lifecycle.State != StateLive && input.SourceKind != "process_output") || !acceptsObservation(preReg, cursorUpdates) {
		return RecordedMatch{}, observationDeclined, nil
	}
	if preReg.Owner != checked.Owner || !reflect.DeepEqual(preReg.Authority, checked.Authority) || !reflect.DeepEqual(preReg.Conditions, checked.Conditions) {
		return RecordedMatch{}, observationDeclined, fmt.Errorf("watch changed during authority validation")
	}
	if authorityErr != nil {
		return RecordedMatch{}, observationDeclined, authorityErr
	}
	if allowed && preReg.Owner.Kind == OwnerJob {
		retired, err := workerRetired(ctx, tx, preReg.Owner.SessionID, preReg.Owner.WorkerJobID)
		if err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
		allowed = !retired
	}
	if !allowed {
		_ = tx.Rollback()
		return RecordedMatch{}, observationDeclined, s.MarkSourceLost(ctx, watchID)
	}
	if isTreeStopping(s, preReg.Owner.SessionID) {
		return RecordedMatch{}, observationDeclined, nil
	}
	if stopped, err := isStoppedTx(ctx, tx, preReg.Owner.SessionID); err != nil || stopped {
		return RecordedMatch{}, observationDeclined, err
	}
	if err := verifyWatchParentGenerationTx(ctx, tx, input.ParentGenerationGuard); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}

	if input.SourceKind == "process_output" {
		if done, err := coalesceOutputTx(ctx, s, tx, preReg, &input, now); done || err != nil || preReg.Lifecycle.State != StateLive {
			return RecordedMatch{}, observationDeclined, err
		}
	}
	if presentation != nil {
		decision, err := claimPresentationTx(ctx, tx, now, preReg.Owner, input.OccurrenceID, ClaimWatchEvidence, false, "")
		if err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
		*presentation = decision
		if decision.AlreadyAdmitted {
			input.RetainedRef = decision.ExistingReceiptID
		} else if !decision.Granted {
			return RecordedMatch{}, observationDeclined, nil
		}
	}
	recorded, outcome, err := insertMatchTx(ctx, tx, strings.TrimSpace(watchID), input, cursorUpdates, now)
	if err != nil || outcome != observationRecorded {
		if err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
		return RecordedMatch{}, outcome, nil
	}
	alreadyAdmitted := presentation != nil && presentation.AlreadyAdmitted
	if alreadyAdmitted {
		if _, err := tx.ExecContext(ctx, "UPDATE watch_matches SET reservation_state='delivered', delivery_id=NULLIF(?,'') WHERE match_id=?", presentation.ExistingReceiptID, recorded.MatchID); err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
	}
	wokeLeases, err := settleSelectedLeasesForWatchTx(ctx, s, tx, recorded.WatchID, now)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, recorded.WatchID)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	if alreadyAdmitted {
		if err := releaseTerminalSlotTx(ctx, tx, &reg, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
	}
	if reg.Owner.Kind != OwnerPerson {
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision); err != nil {
			return RecordedMatch{}, observationDeclined, err
		}
	}
	if err := tx.Commit(); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	NotifyEvents(s)
	if reg.Lifecycle.State == StateTerminal {
		retireWatchRuntime(s, reg.WatchID)
	}
	for _, woke := range wokeLeases {
		s.heap.Remove(KindWaitDeadline, woke.lease.ID)
		notifyLeaseWake(s, ctx, woke.lease, woke.winner)
	}
	if !alreadyAdmitted && len(wokeLeases) == 0 && reg.Owner.Kind == OwnerSession && reg.Lifecycle.Delivery == DeliveryWake {
		s.OfferAmbientWake(reg.Owner.SessionID)
	}
	return recorded, observationRecorded, nil
}

// ProcessPresentationOutcome summarizes how process completion matched watches and presentation claims.
type ProcessPresentationOutcome struct {
	Matches         []RecordedMatch
	Claimed         bool
	TransferredKick bool
}

// RecordProcessDone delivers a process_done completion to every matching live watch in the session.
func (s *Store) RecordProcessDone(ctx context.Context, sessionID string, fact ProcessCompletionFact) ([]RecordedMatch, error) {
	res, err := s.RecordProcessCompletion(ctx, sessionID, fact)
	return res.Matches, err
}

// RecordProcessCompletion records process_done matches and coordinates presentation claims per owner.
func (s *Store) RecordProcessCompletion(ctx context.Context, sessionID string, fact ProcessCompletionFact) (ProcessPresentationOutcome, error) {
	if !s.Configured() {
		return ProcessPresentationOutcome{}, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	handle := strings.TrimSpace(fact.Handle)
	if sessionID == "" || handle == "" {
		return ProcessPresentationOutcome{}, nil
	}
	targets, err := matchingProcessWatches(s, ctx, sessionID, handle)
	if err != nil || len(targets) == 0 {
		return ProcessPresentationOutcome{}, err
	}
	occ := strings.TrimSpace(fact.OccurrenceID)
	if occ == "" {
		occ = "process_done:" + handle
	}
	outcome := fact.Outcome
	if outcome == "" {
		return ProcessPresentationOutcome{}, fmt.Errorf("process completion for %s has no outcome", handle)
	}
	var res ProcessPresentationOutcome
	for _, reg := range targets {
		var decision PresentationDecision
		match, ok, err := recordObservation(ctx, s, reg.WatchID, fact.matchInput(handle, occ), map[string]string{"process_done:" + handle: occ}, &decision)
		if err != nil {
			return res, err
		}
		if decision.AlreadyAdmitted {
			res.Claimed = true
			continue
		}
		if ok && decision.TransferredKick {
			res.TransferredKick = true
		}
		if ok {
			res.Matches = append(res.Matches, match)
			res.Claimed = true
		}
	}
	return res, nil
}

func matchingProcessWatches(s *Store, ctx context.Context, sessionID, handle string) ([]Registration, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id = ? AND state = 'live' ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var matched []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return nil, err
		}
		for _, c := range reg.Conditions {
			if c.Kind != ConditionProcessDone {
				continue
			}
			if len(c.Handles) == 0 || containsHandle(c.Handles, handle) {
				matched = append(matched, reg)
				break
			}
		}
	}
	return matched, rows.Err()
}

func containsHandle(handles []string, want string) bool {
	for _, h := range handles {
		if strings.TrimSpace(h) == want {
			return true
		}
	}
	return false
}

func insertMatchTx(ctx context.Context, tx *sql.Tx, watchID string, input MatchInput, cursorUpdates map[string]string, now time.Time) (RecordedMatch, observationOutcome, error) {
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	if reg.Lifecycle.State != StateLive {
		return RecordedMatch{}, observationDeclined, nil
	}
	if expiredAgent(reg, now) {
		return RecordedMatch{}, observationDeclined, transitionTerminalTx(ctx, tx, reg, OutcomeExpired, now)
	}
	occ := strings.TrimSpace(input.OccurrenceID)
	if occ == "" {
		return RecordedMatch{}, observationDeclined, fmt.Errorf("source occurrence id is required")
	}
	var dup int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM watch_matches WHERE watch_id = ? AND source_occurrence_id = ?`,
		watchID, occ).Scan(&dup); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	if dup > 0 {
		return RecordedMatch{}, observationAlreadyRecorded, nil
	}

	evidenceBytes, retainedRef, err := boundInlineEvidence(input)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	seq := reg.Lifecycle.MatchSeq + 1
	matchID := uuid.NewString()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	restrictedInt := 0
	if input.Restricted {
		restrictedInt = 1
	}
	outcome := input.Outcome
	if outcome == "" {
		outcome = awaitstore.OutcomeMatched
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_matches (
		match_id, watch_id, seq, source_kind, source_occurrence_id, outcome,
		evidence_json, retained_ref, restricted, reservation_state, created_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, 'pending', ?)`,
		matchID, watchID, seq, strings.TrimSpace(input.SourceKind), occ, string(outcome),
		string(evidenceBytes), retainedRef, restrictedInt, nowStr,
	); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}

	for k, v := range cursorUpdates {
		reg.Cursors[k] = v
	}
	cursorJSON, err := json.Marshal(reg.Cursors)
	if err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	nextState := reg.Lifecycle.State
	var nextOutcome any
	var endedAt any
	if input.SourceLost || !reg.Lifecycle.Repeat {
		nextState = StateTerminal
		nextOutcome = string(OutcomeCompleted)
		if input.SourceLost {
			nextOutcome = string(OutcomeSourceLost)
		}
		endedAt = nowStr
	} else if reg.Lifecycle.Outcome != "" {
		nextOutcome = string(reg.Lifecycle.Outcome)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
		SET match_seq = ?, cursors_json = ?, state = ?, terminal_outcome = COALESCE(?, terminal_outcome),
		    ended_at = COALESCE(?, ended_at), revision = revision + 1, updated_at = ?
		WHERE watch_id = ?`,
		seq, string(cursorJSON), string(nextState), nextOutcome, endedAt, nowStr, watchID,
	); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}

	if err := compactBufferedMatchesTx(ctx, tx, reg, nowStr); err != nil {
		return RecordedMatch{}, observationDeclined, err
	}
	return RecordedMatch{
		MatchID:      matchID,
		WatchID:      watchID,
		Handle:       reg.Handle,
		Seq:          seq,
		SourceKind:   strings.TrimSpace(input.SourceKind),
		OccurrenceID: occ,
		Outcome:      string(outcome),
		Evidence:     evidenceBytes,
		RetainedRef:  retainedRef,
		Restricted:   input.Restricted,
	}, observationRecorded, nil
}

func boundInlineEvidence(input MatchInput) ([]byte, string, error) {
	retainedRef := strings.TrimSpace(input.RetainedRef)
	if input.Restricted {
		if retainedRef == "" {
			retainedRef = "restricted:" + input.OccurrenceID
		}
		redacted, err := json.Marshal(map[string]any{
			"kind":         input.SourceKind,
			"outcome":      "redacted",
			"restricted":   true,
			"retained_ref": retainedRef,
		})
		return redacted, retainedRef, err
	}
	payload := input.Evidence
	if payload == nil {
		payload = map[string]any{"kind": input.SourceKind, "outcome": input.Outcome}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, "", err
	}
	if len(encoded) <= MaxInlineMatchBytes {
		return encoded, retainedRef, nil
	}
	if retainedRef == "" {
		retainedRef = "retained:" + input.OccurrenceID
	}
	summary := map[string]any{
		"kind":         input.SourceKind,
		"outcome":      input.Outcome,
		"truncated":    true,
		"retained_ref": retainedRef,
	}
	if reason, ok := payload["reason"].(string); ok && reason != "" {
		summary["reason"] = runeclamp.FitBytes(reason, 256)
	}
	if code, ok := payload["code"]; ok && code != nil {
		if s, isStr := code.(string); isStr {
			if s != "" {
				summary["code"] = runeclamp.FitBytes(s, 256)
			}
		} else {
			summary["code"] = code
		}
	}
	if method, ok := payload["method"].(string); ok && method != "" {
		summary["method"] = runeclamp.FitBytes(method, 32)
	}
	if port, ok := payload["port"]; ok && port != nil {
		summary["port"] = port
	}
	const maxAddressBytes = 256
	for _, key := range []string{"url", "host", "address"} {
		if addr, ok := payload[key].(string); ok && addr != "" {
			summary[key] = runeclamp.FitBytes(addr, maxAddressBytes)
		}
	}
	if report, ok := payload["report"].(string); ok && report != "" {
		summary["excerpt"] = runeclamp.FitBytes(report, 1024)
	}
	clamped, err := json.Marshal(summary)
	if err != nil {
		return nil, "", err
	}
	if len(clamped) > MaxInlineMatchBytes {
		for _, key := range []string{"excerpt", "url", "host", "address", "reason", "code", "method"} {
			v, ok := summary[key].(string)
			if !ok || len(v) == 0 {
				continue
			}
			if len(clamped) <= MaxInlineMatchBytes {
				break
			}
			// Binary search the longest FitBytes(v, mid) whose marshaled JSON stays within MaxInlineMatchBytes.
			delete(summary, key)
			withoutKey, err := json.Marshal(summary)
			if err != nil {
				return nil, "", err
			}
			if len(withoutKey) >= MaxInlineMatchBytes {
				clamped = withoutKey
				continue
			}
			lo, hi := 1, len(v)
			bestBytes := withoutKey
			bestVal := ""
			for lo <= hi {
				mid := lo + (hi-lo)/2
				cand := runeclamp.FitBytes(v, mid)
				summary[key] = cand
				encodedCand, mErr := json.Marshal(summary)
				if mErr != nil {
					return nil, "", mErr
				}
				if len(encodedCand) <= MaxInlineMatchBytes {
					bestBytes = encodedCand
					bestVal = cand
					lo = mid + 1
				} else {
					hi = mid - 1
				}
			}
			if bestVal == "" {
				delete(summary, key)
			} else {
				summary[key] = bestVal
			}
			clamped = bestBytes
		}
	}
	return clamped, retainedRef, nil
}

func compactBufferedMatchesTx(ctx context.Context, tx *sql.Tx, reg Registration, nowStr string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT match_id, seq, outcome FROM watch_matches WHERE watch_id = ? AND reservation_state = 'pending' ORDER BY seq ASC`,
		reg.WatchID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type pendingRow struct {
		id      string
		seq     int
		outcome string
	}
	var pending []pendingRow
	for rows.Next() {
		var r pendingRow
		if err := rows.Scan(&r.id, &r.seq, &r.outcome); err != nil {
			return err
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	if len(pending) <= MaxBufferedMatches {
		return nil
	}
	evictCount := len(pending) - MaxBufferedMatches
	summary := OverflowSummary{WatchID: reg.WatchID}
	if reg.Lifecycle.Overflow != nil {
		summary = *reg.Lifecycle.Overflow
	}
	seenOutcomes := map[string]bool{}
	for _, o := range summary.Outcomes {
		seenOutcomes[o] = true
	}
	for i := 0; i < evictCount; i++ {
		ev := pending[i]
		if summary.FirstSeq == 0 || ev.seq < summary.FirstSeq {
			summary.FirstSeq = ev.seq
		}
		if ev.seq > summary.LastSeq {
			summary.LastSeq = ev.seq
		}
		summary.CompactedCount++
		summary.LatestOutcome = ev.outcome
		if !seenOutcomes[ev.outcome] {
			seenOutcomes[ev.outcome] = true
			summary.Outcomes = append(summary.Outcomes, ev.outcome)
		}
		if awaitstore.Outcome(ev.outcome).Failed() {
			summary.HadFailure = true
		} else if summary.HadFailure {
			summary.HadRecovery = true
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_matches WHERE match_id = ?`, ev.id); err != nil {
			return err
		}
	}
	for i := evictCount; i < len(pending); i++ {
		if summary.HadFailure && !awaitstore.Outcome(pending[i].outcome).Failed() {
			summary.HadRecovery = true
		}
	}
	encoded, err := json.Marshal(summary)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE watch_registrations SET overflow_count = ?, overflow_summary_json = ?, updated_at = ? WHERE watch_id = ?`,
		summary.CompactedCount, string(encoded), nowStr, reg.WatchID)
	return err
}

func loadRegistrationByIDTx(ctx context.Context, tx db.DBTX, watchID string) (Registration, error) {
	return scanRegistration(tx.QueryRowContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id = ?`, watchID))
}

func countPendingMatchesTx(ctx context.Context, tx *sql.Tx, watchID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, countPendingMatchesSQL, watchID).Scan(&n)
	return n, err
}
