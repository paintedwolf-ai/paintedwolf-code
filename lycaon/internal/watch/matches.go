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
	Alternative           int
	SourceKind            string
	OccurrenceID          string
	Outcome               awaitstore.Outcome
	Evidence              map[string]any
	RetainedRef           string
	Restricted            bool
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

func recordObservation(ctx context.Context, s *Store, watchID string, input MatchInput, cursorUpdates map[string]string, presentation *PresentationDecision) (RecordedMatch, bool, error) {
	seen := observation{match: &input, cursors: cursorUpdates, generation: input.ParentGenerationGuard}
	return observe(ctx, s, watchID, func(Registration) observation { return seen }, presentation)
}

// observation is what a fact means for a watch: a match, only an advance of its
// cursors, or nothing.
type observation struct {
	match      *MatchInput
	cursors    map[string]string
	generation *awaitstore.ParentGenerationGuard
}

// observe hands judge the watch as it is stored and keeps its answer in the same
// transaction, so that no other fact comes between.
func observe(ctx context.Context, s *Store, watchID string, judge func(stored Registration) observation, presentation *PresentationDecision) (RecordedMatch, bool, error) {
	if !s.Configured() {
		return RecordedMatch{}, false, fmt.Errorf("watch store is not configured")
	}
	watch, err := checkWatch(ctx, s, strings.TrimSpace(watchID))
	if err != nil {
		return RecordedMatch{}, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	stored, err := loadRegistrationByIDTx(ctx, tx, watch.reg.WatchID)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	now := s.clock.Now()
	if expiredAgent(stored, now) {
		return RecordedMatch{}, false, commitExpiry(ctx, s, tx, stored, now)
	}
	seen := judge(stored)
	if seen.match == nil {
		return RecordedMatch{}, false, commitCursors(ctx, tx, stored, seen, now)
	}
	return commitMatch(ctx, s, tx, watch, seen, presentation, now)
}

// checkedWatch is a watch whose authority was checked. Checking a worktree can
// invoke git, so it happens before the writer transaction.
type checkedWatch struct {
	reg     Registration
	allowed bool
	err     error
}

func checkWatch(ctx context.Context, s *Store, watchID string) (checkedWatch, error) {
	reg, err := loadRegistrationByIDTx(ctx, s.db, watchID)
	if err != nil {
		return checkedWatch{}, err
	}
	allowed, _, err := checkWatchAuthority(s, ctx, reg)
	return checkedWatch{reg: reg, allowed: allowed, err: err}, nil
}

// commitMatch stores a match with its cursors, ends the transaction and wakes
// whoever waits for it.
func commitMatch(ctx context.Context, s *Store, tx *sql.Tx, watch checkedWatch, seen observation, presentation *PresentationDecision, now time.Time) (RecordedMatch, bool, error) {
	watchID := watch.reg.WatchID
	preReg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	input, cursorUpdates := *seen.match, seen.cursors
	if preReg.Lifecycle.State != StateLive && input.SourceKind != "process_output" {
		return RecordedMatch{}, false, nil
	}
	if preReg.Owner != watch.reg.Owner || !reflect.DeepEqual(preReg.Authority, watch.reg.Authority) || !reflect.DeepEqual(preReg.Conditions, watch.reg.Conditions) {
		return RecordedMatch{}, false, fmt.Errorf("watch changed during authority validation")
	}
	if watch.err != nil {
		return RecordedMatch{}, false, watch.err
	}
	allowed := watch.allowed
	if allowed && preReg.Owner.Kind == OwnerJob {
		retired, err := workerRetired(ctx, tx, preReg.Owner.SessionID, preReg.Owner.WorkerJobID)
		if err != nil {
			return RecordedMatch{}, false, err
		}
		allowed = !retired
	}
	if !allowed {
		_ = tx.Rollback()
		return RecordedMatch{}, false, s.MarkSourceLost(ctx, watchID)
	}
	if isTreeStopping(s, preReg.Owner.SessionID) {
		return RecordedMatch{}, false, nil
	}
	if stopped, err := isStoppedTx(ctx, tx, preReg.Owner.SessionID); err != nil || stopped {
		return RecordedMatch{}, false, err
	}
	if err := verifyWatchParentGenerationTx(ctx, tx, seen.generation); err != nil {
		return RecordedMatch{}, false, err
	}

	if input.SourceKind == "process_output" {
		if done, err := coalesceOutputTx(ctx, s, tx, preReg, &input, now); done || err != nil || preReg.Lifecycle.State != StateLive {
			return RecordedMatch{}, false, err
		}
	}
	if presentation != nil {
		decision, err := claimPresentationTx(ctx, tx, now, preReg.Owner, input.OccurrenceID, ClaimWatchEvidence, false, "")
		if err != nil {
			return RecordedMatch{}, false, err
		}
		*presentation = decision
		if decision.AlreadyAdmitted {
			input.RetainedRef = decision.ExistingReceiptID
		} else if !decision.Granted {
			return RecordedMatch{}, false, nil
		}
	}
	recorded, inserted, err := insertMatchTx(ctx, tx, watchID, input, cursorUpdates, now)
	if err != nil || !inserted {
		if err != nil {
			return RecordedMatch{}, false, err
		}
		return RecordedMatch{}, false, nil
	}
	alreadyAdmitted := presentation != nil && presentation.AlreadyAdmitted
	if alreadyAdmitted {
		if _, err := tx.ExecContext(ctx, "UPDATE watch_matches SET reservation_state='delivered', delivery_id=NULLIF(?,'') WHERE match_id=?", presentation.ExistingReceiptID, recorded.MatchID); err != nil {
			return RecordedMatch{}, false, err
		}
	}
	wokeLeases, err := settleSelectedLeasesForWatchTx(ctx, s, tx, recorded.WatchID, now)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, recorded.WatchID)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	if alreadyAdmitted {
		if err := releaseTerminalSlotTx(ctx, tx, &reg, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return RecordedMatch{}, false, err
		}
	}
	if reg.Owner.Kind != OwnerPerson {
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision); err != nil {
			return RecordedMatch{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return RecordedMatch{}, false, err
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
	return recorded, true, nil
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

func insertMatchTx(ctx context.Context, tx *sql.Tx, watchID string, input MatchInput, cursorUpdates map[string]string, now time.Time) (RecordedMatch, bool, error) {
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	if reg.Lifecycle.State != StateLive {
		return RecordedMatch{}, false, nil
	}
	if expiredAgent(reg, now) {
		return RecordedMatch{}, false, transitionTerminalTx(ctx, tx, reg, OutcomeExpired, now)
	}
	occ := strings.TrimSpace(input.OccurrenceID)
	if occ == "" {
		return RecordedMatch{}, false, fmt.Errorf("source occurrence id is required")
	}
	var dup int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM watch_matches WHERE watch_id = ? AND source_occurrence_id = ?`,
		watchID, occ).Scan(&dup); err != nil {
		return RecordedMatch{}, false, err
	}
	if dup > 0 {
		return RecordedMatch{}, false, nil
	}

	evidenceBytes, retainedRef, err := boundInlineEvidence(input)
	if err != nil {
		return RecordedMatch{}, false, err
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
		return RecordedMatch{}, false, err
	}

	for k, v := range cursorUpdates {
		reg.Cursors[k] = v
	}
	cursorJSON, err := json.Marshal(reg.Cursors)
	if err != nil {
		return RecordedMatch{}, false, err
	}
	nextState := reg.Lifecycle.State
	var nextOutcome any
	var endedAt any
	if !reg.Lifecycle.Repeat {
		nextState = StateTerminal
		nextOutcome = string(OutcomeCompleted)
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
		return RecordedMatch{}, false, err
	}

	if err := compactBufferedMatchesTx(ctx, tx, reg, nowStr); err != nil {
		return RecordedMatch{}, false, err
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
	}, true, nil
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
	if report, ok := payload["report"].(string); ok && report != "" {
		summary["excerpt"] = runeclamp.ClampBytes(report, 1024)
	}
	clamped, err := json.Marshal(summary)
	if err != nil {
		return nil, "", err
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
